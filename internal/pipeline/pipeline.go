// Package pipeline implements the unified engine.Service orchestrator coordinating
// routing, scheduling, parallel engine dispatch, RRF fusion, 3-state verdicts, caching,
// direct entity lookups, and Scrape-aligned search_batch file spilling.
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/fusion"
	"github.com/webtile-oss/search/internal/router"
	"github.com/webtile-oss/search/internal/serr"
	"github.com/webtile-oss/search/internal/version"
)

var (
	_ engine.Service = (*Pipeline)(nil)

	paperDOIRegex   = regexp.MustCompile(`(?i)^10\.\d{4,9}/\S+$`)
	paperArxivRegex = regexp.MustCompile(`(?i)^(?:arxiv:\s*(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[a-z]{2})?/\d{7})(?:v\d+)?|(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[a-z]{2})?/\d{7})(?:v\d+)?|https?://arxiv\.org/(?:abs|pdf)/(?:\d{4}\.\d{4,5}|[a-z-]+(?:\.[a-z]{2})?/\d{7})(?:v\d+)?(?:\.pdf)?/?)$`)
)

// Option configures optional dependencies on Pipeline.
type Option func(*Pipeline)

// WithLookPath overrides exec.LookPath for sibling tool detection in Engines().
func WithLookPath(fn func(string) (string, error)) Option {
	return func(p *Pipeline) {
		if fn != nil {
			p.lookPath = fn
		}
	}
}

// WithClock overrides the clock used for spill timestamps and latency calculations.
func WithClock(fn func() time.Time) Option {
	return func(p *Pipeline) {
		if fn != nil {
			p.now = fn
		}
	}
}

const (
	defaultRescueTimeout    = 1500 * time.Millisecond
	defaultSoftTailAfterHit = 1500 * time.Millisecond
	defaultSoftTailMaxStart = 2500 * time.Millisecond
	// softTailFallbackMinHits is the hit count at which the soft tail may also cut fallback engines.
	softTailFallbackMinHits = 5
	ddgCooldownHint         = `DuckDuckGo is in cooldown; run "webtile-search searxng init" and set WEBTILE_SEARCH_SEARXNG_URL for reliable self-hosted web search.`
)

type tailConfig struct {
	rescueCap    time.Duration
	softAfterHit time.Duration
	softMaxStart time.Duration
}

// Pipeline orchestrates search, batch search, lookup, engine inspection, and readiness checks.
type Pipeline struct {
	cfg         config.Config
	engines     []engine.Engine
	enginesByID map[string]engine.Engine
	lookupByID  map[string]engine.LookupEngine
	norm        engine.URLNormalizer
	cache       engine.ResultCache
	sched       engine.Scheduler
	metrics     engine.MetricsRecorder
	reranker    engine.Reranker
	lookPath    func(string) (string, error)
	now         func() time.Time
	tailCfg     tailConfig
}

// New constructs a Pipeline and registers engine rate policies with sched.
func New(
	cfg config.Config,
	engines []engine.Engine,
	norm engine.URLNormalizer,
	cache engine.ResultCache,
	sched engine.Scheduler,
	metrics engine.MetricsRecorder,
	reranker engine.Reranker,
	opts ...Option,
) *Pipeline {
	p := &Pipeline{
		cfg:         cfg,
		engines:     append([]engine.Engine(nil), engines...),
		enginesByID: make(map[string]engine.Engine, len(engines)),
		lookupByID:  make(map[string]engine.LookupEngine),
		norm:        norm,
		cache:       cache,
		sched:       sched,
		metrics:     metrics,
		reranker:    reranker,
		lookPath:    exec.LookPath,
		now:         time.Now,
		tailCfg: tailConfig{
			rescueCap:    defaultRescueTimeout,
			softAfterHit: defaultSoftTailAfterHit,
			softMaxStart: defaultSoftTailMaxStart,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	for _, e := range p.engines {
		if e == nil {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(e.ID()))
		p.enginesByID[id] = e
		if le, ok := e.(engine.LookupEngine); ok {
			p.lookupByID[id] = le
		}
		if p.sched != nil {
			p.sched.RegisterPolicy(e.ID(), e.RatePolicy())
		}
	}
	return p
}

// Search executes a single routed, fused, and conditionally cached search query.
func (p *Pipeline) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	return p.search(ctx, q, false)
}

func (p *Pipeline) search(ctx context.Context, q engine.Query, batchMode bool) (engine.SearchResult, error) {
	start := p.now()
	if err := q.ApplyDefaults(); err != nil {
		return engine.SearchResult{}, err
	}
	if err := validateSearchFilters(q, p.enginesByID); err != nil {
		return engine.SearchResult{}, err
	}

	cacheKey := searchCacheKey(q)
	if !q.NoCache && p.cache != nil {
		if val, age, ok := p.cache.Get(cacheKey); ok {
			if cached, ok := val.(engine.SearchResult); ok {
				cloned := cloneSearchResult(cached)
				cloned.CacheHit = true
				cloned.AgeMs = age.Milliseconds()
				if p.metrics != nil {
					p.metrics.RecordSearch(q.Vertical, cloned.Status, p.now().Sub(start), true)
				}
				return cloned, nil
			}
		}
	}

	execSearch := func(runCtx context.Context) (any, error) {
		return p.executeSearch(runCtx, q, cacheKey, batchMode)
	}

	var (
		raw any
		err error
	)
	if p.sched != nil {
		raw, err = p.sched.DoSingleflight(ctx, cacheKey, execSearch)
	} else {
		raw, err = execSearch(ctx)
	}
	if err != nil {
		return engine.SearchResult{}, err
	}
	res, ok := raw.(engine.SearchResult)
	if !ok {
		return engine.SearchResult{}, serr.New(serr.CodeInternal, "unexpected singleflight result type")
	}
	return cloneSearchResult(res), nil
}

func (p *Pipeline) executeSearch(ctx context.Context, q engine.Query, cacheKey string, batchMode bool) (engine.SearchResult, error) {
	start := p.now()
	tctx, cancel := context.WithTimeout(ctx, time.Duration(q.TimeoutMs)*time.Millisecond)
	defer cancel()

	rr := router.RoutePlan(q, p.engines)
	routing := rr.Info

	engineQuery := q
	if rr.NormalizedQuery != "" {
		engineQuery.Query = rr.NormalizedQuery
	}

	var webIncludeDomains []string
	if len(rr.WebFallbackDomains) > 0 && len(q.IncludeDomains) == 0 {
		webIncludeDomains = append([]string(nil), rr.WebFallbackDomains...)
	}

	// Explicit eco:pkg docs queries (e.g. "npm:zod" with vertical:"docs") scope web engines
	// strictly to the verified package docs domain. Unprefixed docs queries (e.g. "SQLite FTS5 ...")
	// run docs resolution concurrently and apply any guessed domain only as a soft ranking boost
	// so valid web results are never wiped out by an unrelated package wrapper.
	type docsResolveOutcome struct {
		domain   string
		llmsHits []engine.RawHit
		llmsTel  *engine.Telemetry
	}
	var docsCh chan docsResolveOutcome
	var extraHitSets []fusion.EngineHitSet
	var extraTelemetry []engine.Telemetry
	if routing.ResolvedVertical == engine.VerticalDocs && len(q.IncludeDomains) == 0 && len(q.IncludeEngines) == 0 {
		explicitEcoDocs := rr.NormalizedQuery != "" && !strings.EqualFold(strings.TrimSpace(rr.NormalizedQuery), strings.TrimSpace(q.Query))
		if explicitEcoDocs {
			docDomain, llmsHits, llmsTel := p.resolveDocsDomain(tctx, q.Query)
			if docDomain != "" {
				webIncludeDomains = []string{docDomain}
			}
			if llmsTel != nil {
				extraTelemetry = append(extraTelemetry, *llmsTel)
				if p.metrics != nil {
					p.metrics.RecordEngine("llms_txt", engine.TierA, llmsTel.Status, time.Duration(llmsTel.DurationMs)*time.Millisecond)
				}
			}
			if len(llmsHits) > 0 {
				extraHitSets = append(extraHitSets, fusion.EngineHitSet{
					EngineID: "llms_txt",
					Tier:     engine.TierA,
					Hits:     llmsHits,
				})
			}
		} else {
			docsCh = make(chan docsResolveOutcome, 1)
			go func() {
				d, lh, lt := p.resolveDocsDomain(tctx, q.Query)
				docsCh <- docsResolveOutcome{domain: d, llmsHits: lh, llmsTel: lt}
			}()
		}
	}

	// When a healthy Tier C engine (e.g. local SearXNG) is selected and the caller did not
	// explicitly pin engines, defer Tier B engines (ddg/mwmbl) as automatic failover rather
	// than burning latency and verdicts on slow/blocked Tier B scrapers every query.
	primarySelected := rr.Selected
	var tierBFailover []engine.Engine
	if len(q.IncludeEngines) == 0 {
		primarySelected, tierBFailover = p.splitHealthyTierCPrimary(rr.Selected)
		if len(tierBFailover) > 0 {
			ids := make([]string, 0, len(primarySelected))
			for _, e := range primarySelected {
				ids = append(ids, e.ID())
			}
			routing.SelectedEngines = ids
		}
	}

	// Reserve rescue headroom on interactive auto/web queries (or short-circuit queries with web fallback)
	// so a backed-up or slow upstream can never burn 100% of tctx and starve fallback/rescue.
	canRescue := !batchMode && len(q.IncludeEngines) == 0 && (q.Vertical == "" || q.Vertical == engine.VerticalAuto || q.Vertical == engine.VerticalWeb)
	hasFallback := !batchMode && len(q.IncludeEngines) == 0 && ((rr.ShortCircuit && len(rr.WebFallback) > 0) || len(tierBFailover) > 0)
	primaryCtx := tctx
	if canRescue || hasFallback {
		rescueCap := p.tailCfg.rescueCap
		if rescueCap <= 0 {
			rescueCap = defaultRescueTimeout
		}
		if dl, ok := tctx.Deadline(); ok {
			if rem := time.Until(dl); rem > rescueCap+500*time.Millisecond {
				budget := rem - rescueCap
				// Only cap short-circuit primary budget tightly for package prefixes (npm:/go:/cargo:),
				// keeping full 6.5 s budget for multi-engine papers/code/discussions verticals.
				if rr.ShortCircuit && rr.ShortCircuitEco != "" && len(rr.WebFallback) > 0 && budget > 3500*time.Millisecond {
					budget = 3500 * time.Millisecond
				}
				var primaryCancel context.CancelFunc
				primaryCtx, primaryCancel = context.WithTimeout(tctx, budget)
				defer primaryCancel()
			}
		}
	}

	telemetry, hitSets := p.dispatchEngines(tctx, primaryCtx, engineQuery, primarySelected, webIncludeDomains, true, batchMode)

	// Automatic Tier B failover if healthy Tier C primary returned zero hits.
	if len(tierBFailover) > 0 && len(hitSets) == 0 && tctx.Err() == nil {
		fbTel, fbHits := p.dispatchEngines(tctx, tctx, engineQuery, tierBFailover, webIncludeDomains, true, batchMode)
		telemetry = append(telemetry, fbTel...)
		hitSets = append(hitSets, fbHits...)
		for _, fb := range tierBFailover {
			routing.SelectedEngines = appendUniqueID(routing.SelectedEngines, fb.ID())
		}
		routing.Reason += " -> Tier-B failover"
	}

	// Runtime web fallback when exact DOI/arXiv, ecosystem-prefix, or explicit vertical short-circuit returns zero hits.
	if rr.ShortCircuit && len(q.IncludeEngines) == 0 && len(hitSets) == 0 && len(rr.WebFallback) > 0 && tctx.Err() == nil {
		fbEngines, _ := p.splitHealthyTierCPrimary(rr.WebFallback)
		fbTel, fbHits := p.dispatchEngines(tctx, tctx, engineQuery, fbEngines, webIncludeDomains, true, batchMode)
		telemetry = append(telemetry, fbTel...)
		hitSets = append(hitSets, fbHits...)
		for _, fb := range fbEngines {
			routing.SelectedEngines = appendUniqueID(routing.SelectedEngines, fb.ID())
		}
		routing.Reason += " -> web fallback"
	}

	var boostDomains []string
	if docsCh != nil {
		// Wait briefly for concurrent docs resolution if it has not already finished.
		var docRes docsResolveOutcome
		select {
		case docRes = <-docsCh:
		case <-time.After(150 * time.Millisecond):
		case <-tctx.Done():
		}
		if docRes.domain != "" {
			boostDomains = []string{docRes.domain}
		}
		if docRes.llmsTel != nil {
			extraTelemetry = append(extraTelemetry, *docRes.llmsTel)
			if p.metrics != nil {
				p.metrics.RecordEngine("llms_txt", engine.TierA, docRes.llmsTel.Status, time.Duration(docRes.llmsTel.DurationMs)*time.Millisecond)
			}
		}
		if len(docRes.llmsHits) > 0 {
			extraHitSets = append(extraHitSets, fusion.EngineHitSet{
				EngineID: "llms_txt",
				Tier:     engine.TierA,
				Hits:     docRes.llmsHits,
			})
		}
	}

	if len(extraTelemetry) > 0 {
		telemetry = append(extraTelemetry, telemetry...)
	}
	if len(extraHitSets) > 0 {
		hitSets = append(extraHitSets, hitSets...)
	}

	rescueRan := false
fusePass:
	fused, err := fusion.FuseWithOptions(tctx, q, hitSets, p.norm, p.reranker, fusion.Options{
		WebIncludeDomains: webIncludeDomains,
		BoostDomains:      boostDomains,
		ReferenceYear:     p.now().UTC().Year(),
		ReferenceTime:     p.now().UTC(),
	})
	if err != nil {
		return engine.SearchResult{}, err
	}

	// Cross-tier degraded-web rescue: when auto/web loses Tier B web engines and
	// returns thin or empty results, run a bounded Tier A rescue pass.
	if !rescueRan && tctx.Err() == nil && shouldRunDegradedTierARescue(q, telemetry, fused) {
		rescueEngines := p.filterHealthyRescueEngines(router.SelectTierARescue(engineQuery, p.engines, routing.SelectedEngines))
		if len(rescueEngines) > 0 {
			rescueTimeout := p.tailCfg.rescueCap
			if rescueTimeout <= 0 {
				rescueTimeout = defaultRescueTimeout
			}
			rescueCtx, rescueCancel := context.WithTimeout(tctx, rescueTimeout)
			rescueTel, rescueHits := p.dispatchEngines(tctx, rescueCtx, engineQuery, rescueEngines, nil, false, false)
			rescueCancel()

			if len(rescueTel) > 0 {
				rescueRan = true
				telemetry = append(telemetry, rescueTel...)
				for _, re := range rescueEngines {
					routing.SelectedEngines = appendUniqueID(routing.SelectedEngines, re.ID())
				}
				routing.Reason += " -> degraded Tier-A rescue"
			}
			if len(rescueHits) > 0 {
				hitSets = append(hitSets, rescueHits...)
				goto fusePass
			}
		}
	}

	verdict, singleEngineEmpty := computeVerdict(telemetry, len(fused.Results))
	if rescueRan && verdict == engine.VerdictOK {
		// Preserve 3-state verdict honesty when Tier B web was degraded (including cooldown_skipped)
		// and Tier A cross-tier rescue supplied results.
		verdict = engine.VerdictPartial
		singleEngineEmpty = false
	}
	dur := p.now().Sub(start)

	res := engine.SearchResult{
		Status:            verdict,
		Query:             q.Query,
		Routing:           routing,
		Results:           fused.Results,
		Engines:           telemetry,
		TotalCandidates:   fused.TotalCandidates,
		Truncated:         fused.Truncated,
		SingleEngineEmpty: singleEngineEmpty,
		CacheHit:          false,
		DurationMs:        dur.Milliseconds(),
	}

	if p.cache != nil && !q.NoCache {
		if ttl := p.cacheTTLForResult(verdict, telemetry); ttl > 0 {
			p.cache.Set(cacheKey, cloneSearchResult(res), ttl, int64(serializedLen(res)))
		}
	}
	if p.metrics != nil {
		p.metrics.RecordSearch(q.Vertical, res.Status, dur, false)
	}
	return res, nil
}

type engineOutcome struct {
	tel engine.Telemetry
	hs  *fusion.EngineHitSet
}

func (p *Pipeline) dispatchEngines(queryCtx, ctx context.Context, q engine.Query, selected []engine.Engine, webIncludeDomains []string, allowSubstitute, batchMode bool) ([]engine.Telemetry, []fusion.EngineHitSet) {
	if len(selected) == 0 {
		return nil, nil
	}

	selectedIDs := make(map[string]bool, len(selected))
	for _, e := range selected {
		selectedIDs[strings.ToLower(e.ID())] = true
	}
	excludedIDs := make(map[string]bool, len(q.ExcludeEngines))
	for _, id := range q.ExcludeEngines {
		excludedIDs[strings.ToLower(strings.TrimSpace(id))] = true
	}

	// Check cooldown-skipped engines and try substituting healthy engines of the same tier and vertical.
	active := make([]engine.Engine, 0, len(selected))
	var skippedTelemetry []engine.Telemetry

	isExactDOI := paperDOIRegex.MatchString(strings.TrimSpace(q.Query))
	for _, e := range selected {
		// OpenAlex singleton DOI lookups (/works/https://doi.org/...) are unmetered and
		// do not share the keyless daily /works?search= quota; keep them available even
		// if search quota opened the openalex circuit.
		bypassCooldown := isExactDOI && strings.EqualFold(e.ID(), "openalex")
		if p.sched != nil && !bypassCooldown {
			if ok, retryAfter := p.sched.Allow(e.ID()); !ok {
				skippedTelemetry = append(skippedTelemetry, engine.Telemetry{
					Engine:      e.ID(),
					Tier:        e.Tier(),
					Status:      engine.StatusCooldownSkipped,
					RetryAfterS: int(math.Ceil(retryAfter.Seconds())),
					Reason:      "circuit or rate-limit cooldown",
				})
				if allowSubstitute {
					if sub := p.findHealthySubstitute(q, e, selectedIDs, excludedIDs); sub != nil {
						selectedIDs[strings.ToLower(sub.ID())] = true
						active = append(active, sub)
					}
				}
				continue
			}
		}
		active = append(active, e)
	}

	if len(active) == 0 {
		return skippedTelemetry, nil
	}

	type indexedOutcome struct {
		idx int
		out engineOutcome
	}

	dispatchStart := p.now()
	outcomes := make([]engineOutcome, len(active))
	ch := make(chan indexedOutcome, len(active))

	var softCancels []context.CancelFunc
	// Fallback engines (engine.FallbackEngine) are slow by design: they are
	// soft-cut only once the query already holds softTailFallbackMinHits hits.
	var fallbackCancels []context.CancelFunc
	hitsSoFar := 0
	cancelFallbacksIfEnough := func() {
		if hitsSoFar >= softTailFallbackMinHits {
			for _, cancelFn := range fallbackCancels {
				cancelFn()
			}
		}
	}
	var softTailFired atomic.Bool
	canSoftTail := len(active) > 1 && p.tailCfg.softAfterHit > 0 && p.tailCfg.softMaxStart > 0

	for i, eng := range active {
		runCtx := ctx
		bestEffort := canSoftTail && isSoftTailEngine(eng)
		if bestEffort {
			var cancelFn context.CancelFunc
			runCtx, cancelFn = context.WithCancel(ctx)
			if _, fallback := eng.(engine.FallbackEngine); fallback {
				fallbackCancels = append(fallbackCancels, cancelFn)
			} else {
				softCancels = append(softCancels, cancelFn)
			}
		}
		go func(idx int, e engine.Engine, engCtx context.Context, isBestEffort bool) {
			eq := q
			if len(webIncludeDomains) > 0 && (e.Tier() == engine.TierB || e.Tier() == engine.TierC) && len(eq.IncludeDomains) == 0 {
				eq.IncludeDomains = append([]string(nil), webIncludeDomains...)
			}
			ch <- indexedOutcome{
				idx: idx,
				out: p.runSingleEngineWithTail(queryCtx, ctx, engCtx, eq, e, isBestEffort, batchMode, &softTailFired),
			}
		}(i, eng, runCtx, bestEffort)
	}

	var softTimer *time.Timer
	var softTimerCh <-chan time.Time
	softArmed := false
	defer func() {
		if softTimer != nil {
			softTimer.Stop()
		}
		for _, cancelFn := range softCancels {
			cancelFn()
		}
		for _, cancelFn := range fallbackCancels {
			cancelFn()
		}
	}()

	for remaining := len(active); remaining > 0; {
		select {
		case item := <-ch:
			outcomes[item.idx] = item.out
			remaining--
			if item.out.hs != nil {
				hitsSoFar += len(item.out.hs.Hits)
			}
			if softTailFired.Load() {
				cancelFallbacksIfEnough()
			}
			if remaining > 0 && !softArmed && len(softCancels)+len(fallbackCancels) > 0 && item.out.hs != nil && len(item.out.hs.Hits) > 0 {
				softArmed = true
				elapsed := p.now().Sub(dispatchStart)
				afterHit := p.tailCfg.softAfterHit
				// When a fast engine already returned a full result set or Tier C answered,
				// use a compact grace window rather than idling for 1.5 s behind slow tail engines.
				if item.out.hs.Tier == engine.TierC || len(item.out.hs.Hits) >= max(q.MaxResults, 5) {
					afterHit = min(afterHit, 350*time.Millisecond)
				}
				remToMax := p.tailCfg.softMaxStart - elapsed
				wait := min(remToMax, afterHit)
				if wait <= 0 {
					softTailFired.Store(true)
					for _, cancelFn := range softCancels {
						cancelFn()
					}
					cancelFallbacksIfEnough()
				} else {
					softTimer = time.NewTimer(wait)
					softTimerCh = softTimer.C
				}
			}
		case <-softTimerCh:
			softTimerCh = nil
			softTailFired.Store(true)
			for _, cancelFn := range softCancels {
				cancelFn()
			}
			cancelFallbacksIfEnough()
		}
	}

	telemetry := make([]engine.Telemetry, 0, len(skippedTelemetry)+len(outcomes))
	telemetry = append(telemetry, skippedTelemetry...)
	hitSets := make([]fusion.EngineHitSet, 0, len(outcomes))
	for _, out := range outcomes {
		telemetry = append(telemetry, out.tel)
		if out.hs != nil && len(out.hs.Hits) > 0 {
			hitSets = append(hitSets, *out.hs)
		}
	}
	return telemetry, hitSets
}

func isDegradedStatus(st engine.Status) bool {
	switch st {
	case engine.StatusBlocked, engine.StatusRateLimited, engine.StatusCooldownSkipped,
		engine.StatusTimeout, engine.StatusError, engine.StatusParseDrift:
		return true
	default:
		return false
	}
}

func (p *Pipeline) splitHealthyTierCPrimary(selected []engine.Engine) (primary, tierBFailover []engine.Engine) {
	hasHealthyTierC := false
	hasTierB := false
	for _, e := range selected {
		if e == nil {
			continue
		}
		if e.Tier() == engine.TierB {
			hasTierB = true
		}
		if e.Tier() == engine.TierC && e.Enabled() {
			if p.sched == nil {
				hasHealthyTierC = true
			} else {
				ci := p.sched.Circuit(e.ID())
				if !strings.EqualFold(ci.State, "open") && ci.CooldownRemaining <= 0 {
					hasHealthyTierC = true
				}
			}
		}
	}
	if !hasHealthyTierC || !hasTierB {
		return selected, nil
	}
	primary = make([]engine.Engine, 0, len(selected))
	tierBFailover = make([]engine.Engine, 0, 2)
	for _, e := range selected {
		if e != nil && e.Tier() == engine.TierB {
			tierBFailover = append(tierBFailover, e)
		} else {
			primary = append(primary, e)
		}
	}
	return primary, tierBFailover
}

func isSoftTailEngine(e engine.Engine) bool {
	if e == nil {
		return false
	}
	if e.Tier() == engine.TierB {
		return true
	}
	id := strings.ToLower(e.ID())
	if id == "gdelt" || id == "arxiv" {
		return true
	}
	// Unauthenticated GitHub enforces 10 req/min and queues heavily under concurrency.
	if id == "github" && !e.KeyConfigured() {
		return true
	}
	return false
}

func shouldRunDegradedTierARescue(q engine.Query, telemetry []engine.Telemetry, fused fusion.FusedResult) bool {
	if len(q.IncludeEngines) > 0 {
		return false
	}
	if q.Vertical != "" && q.Vertical != engine.VerticalAuto && q.Vertical != engine.VerticalWeb {
		return false
	}
	if !hasDegradedTierB(telemetry) {
		return false
	}
	minResults := 3
	if q.MaxResults > 0 && q.MaxResults < minResults {
		minResults = q.MaxResults
	}
	return len(fused.Results) < minResults || fused.TotalCandidates < 5
}

func hasDegradedTierB(telemetry []engine.Telemetry) bool {
	for _, t := range telemetry {
		if t.Tier == engine.TierB && isDegradedStatus(t.Status) {
			return true
		}
	}
	return false
}

func (p *Pipeline) filterHealthyRescueEngines(candidates []engine.Engine) []engine.Engine {
	if len(candidates) == 0 {
		return nil
	}
	if p.sched == nil {
		return candidates
	}
	healthy := make([]engine.Engine, 0, len(candidates))
	for _, c := range candidates {
		ci := p.sched.Circuit(c.ID())
		if strings.EqualFold(ci.State, "open") || ci.CooldownRemaining > 0 {
			continue
		}
		healthy = append(healthy, c)
	}
	return healthy
}

func appendUniqueID(ids []string, id string) []string {
	for _, existing := range ids {
		if strings.EqualFold(existing, id) {
			return ids
		}
	}
	return append(ids, id)
}

func (p *Pipeline) findHealthySubstitute(q engine.Query, skipped engine.Engine, selectedIDs, excludedIDs map[string]bool) engine.Engine {
	if len(q.IncludeEngines) > 0 {
		return nil
	}
	// A dedicated fallback (engine.FallbackEngine) for the skipped engine wins over any
	// other substitute; fallbacks for other engines are never used as generic substitutes.
	for _, cand := range p.engines {
		fb, ok := cand.(engine.FallbackEngine)
		if !ok || !strings.EqualFold(fb.FallbackFor(), skipped.ID()) || !cand.SupportsSearch() || !cand.Enabled() {
			continue
		}
		id := strings.ToLower(cand.ID())
		if selectedIDs[id] || excludedIDs[id] {
			continue
		}
		if p.sched != nil {
			if ok, _ := p.sched.Allow(cand.ID()); !ok {
				continue
			}
		}
		return cand
	}
	tier := skipped.Tier()
	for _, cand := range p.engines {
		if cand == nil || !cand.SupportsSearch() || !cand.Enabled() || cand.Tier() != tier {
			continue
		}
		if _, fallback := cand.(engine.FallbackEngine); fallback {
			continue
		}
		id := strings.ToLower(cand.ID())
		if selectedIDs[id] || excludedIDs[id] {
			continue
		}
		if tier == engine.TierA {
			if q.Vertical != "" && q.Vertical != engine.VerticalAuto {
				if !engineHasVertical(cand, q.Vertical) {
					continue
				}
			} else if !sharesVertical(cand, skipped) {
				continue
			}
		}
		if p.sched != nil {
			if ok, _ := p.sched.Allow(cand.ID()); !ok {
				continue
			}
		}
		return cand
	}
	return nil
}

func sharesVertical(a, b engine.Engine) bool {
	for _, va := range a.Verticals() {
		if engineHasVertical(b, va) {
			return true
		}
	}
	return false
}

func (p *Pipeline) runSingleEngine(ctx context.Context, q engine.Query, e engine.Engine) engineOutcome {
	return p.runSingleEngineWithTail(ctx, ctx, ctx, q, e, false, false, nil)
}

func (p *Pipeline) runSingleEngineWithTail(queryCtx, parentCtx, engCtx context.Context, q engine.Query, e engine.Engine, bestEffort, batchMode bool, softTailFired *atomic.Bool) engineOutcome {
	var out engineOutcome
	start := p.now()

	// In SearchBatch, let Tier B engines pace cleanly through per-engine rate limits (e.g. DDG 0.5 req/s)
	// under parentCtx while still fast-failing on CooldownError if the circuit opens and capping in-flight HTTP.
	acquireCtx := engCtx
	if batchMode && e.Tier() == engine.TierB {
		acquireCtx = parentCtx
	}

	bypassCooldown := paperDOIRegex.MatchString(strings.TrimSpace(q.Query)) && strings.EqualFold(e.ID(), "openalex")
	if p.sched != nil && !bypassCooldown {
		release, err := p.sched.Acquire(acquireCtx, e.ID(), e.Tier())
		if err != nil {
			releaseProbe(p.sched, e.ID())
			var ce cooldownError
			if errors.As(err, &ce) {
				out.tel = engine.Telemetry{
					Engine:      e.ID(),
					Tier:        e.Tier(),
					Status:      engine.StatusCooldownSkipped,
					RetryAfterS: int(math.Ceil(ce.CooldownRetryAfter().Seconds())),
					Reason:      "circuit or rate-limit cooldown",
				}
				return out
			}
			dur := p.now().Sub(start)
			st := classifyAcquireError(err)
			reason := err.Error()
			if bestEffort && softTailFired != nil && softTailFired.Load() && parentCtx.Err() == nil && st == engine.StatusTimeout {
				reason = "soft tail cutoff"
			}
			if p.metrics != nil {
				p.metrics.RecordEngine(e.ID(), e.Tier(), st, dur)
			}
			out.tel = engine.Telemetry{
				Engine:     e.ID(),
				Tier:       e.Tier(),
				Status:     st,
				DurationMs: dur.Milliseconds(),
				Reason:     reason,
			}
			return out
		}
		defer release()

		// Guard against circuits that tripped while queued on schedulers that do not return CooldownError.
		if ci := p.sched.Circuit(e.ID()); strings.EqualFold(ci.State, "open") || ci.CooldownRemaining > 0 {
			releaseProbe(p.sched, e.ID())
			out.tel = engine.Telemetry{
				Engine:      e.ID(),
				Tier:        e.Tier(),
				Status:      engine.StatusCooldownSkipped,
				RetryAfterS: int(math.Ceil(ci.CooldownRemaining.Seconds())),
				Reason:      "circuit or rate-limit cooldown",
			}
			return out
		}
	}

	searchCtx := engCtx
	var batchCancel context.CancelFunc
	if batchMode && e.Tier() == engine.TierB && bestEffort && softTailFired != nil && softTailFired.Load() && parentCtx.Err() == nil {
		capDur := p.tailCfg.softAfterHit
		if capDur <= 0 {
			capDur = defaultSoftTailAfterHit
		}
		searchCtx, batchCancel = context.WithTimeout(parentCtx, capDur)
		defer batchCancel()
	}

	sq, focusNote, titleWords := focusQuery(q, e)
	resp := e.Search(searchCtx, sq)
	resp = p.retryCoreKeywords(searchCtx, sq, e, resp)
	if focusNote != "" {
		if len(titleWords) > 0 && len(resp.Hits) > 0 {
			var dropped int
			resp.Hits, dropped = filterByTitleWords(resp.Hits, titleWords)
			if dropped > 0 {
				focusNote += fmt.Sprintf("; dropped %d hits whose title shares no query word", dropped)
			}
			if len(resp.Hits) == 0 && resp.Status == engine.StatusOK {
				resp.Status = engine.StatusEmpty
			}
		}
		resp.Reason = joinReason(focusNote, resp.Reason)
	}
	fillURLDates(resp.Hits, p.now())
	dur := resp.Duration
	if dur <= 0 {
		dur = p.now().Sub(start)
	}

	softCut := bestEffort && softTailFired != nil && softTailFired.Load() && parentCtx.Err() == nil && resp.Status == engine.StatusTimeout
	if softCut {
		resp.Reason = "soft tail cutoff"
	}
	// Sub-budget timeout: primary rescue-headroom reservation or bounded rescueCtx cap expired
	// while the overall query deadline (queryCtx) was still alive.
	subBudgetCut := parentCtx.Err() != nil && queryCtx.Err() == nil && resp.Status == engine.StatusTimeout

	// RecordOutcome runs BEFORE deferred release() so queued storm callers immediately observe
	// newly opened circuits (for example DDG HTTP 202) and skip without hammering upstream.
	if p.sched != nil && !bypassCooldown {
		if (softCut && !strings.EqualFold(e.ID(), "gdelt")) || (subBudgetCut && !strings.EqualFold(e.ID(), "gdelt")) {
			// Do not let soft tail cutoffs or internal sub-budgets unfairly trip healthy breakers.
			releaseProbe(p.sched, e.ID())
		} else {
			p.sched.RecordOutcome(e.ID(), resp.Status, resp.RetryAfter)
		}
	}
	if p.metrics != nil {
		p.metrics.RecordEngine(e.ID(), e.Tier(), resp.Status, dur)
	}

	out.tel = engine.Telemetry{
		Engine:      e.ID(),
		Tier:        e.Tier(),
		Status:      resp.Status,
		ResultCount: len(resp.Hits),
		DurationMs:  dur.Milliseconds(),
		Reason:      resp.Reason,
		RetryAfterS: int(math.Ceil(resp.RetryAfter.Seconds())),
	}
	if len(resp.Hits) > 0 {
		out.hs = &fusion.EngineHitSet{
			EngineID: e.ID(),
			Tier:     e.Tier(),
			Hits:     resp.Hits,
		}
	}
	return out
}

func (p *Pipeline) resolveDocsDomain(ctx context.Context, query string) (string, []engine.RawHit, *engine.Telemetry) {
	eco, pkg, ok := router.ExtractDocsPackageHint(query)
	if !ok {
		return "", nil, nil
	}

	var candidates []string
	if eco != "" {
		candidates = []string{ecosystemToEngineID(eco)}
	} else {
		candidates = []string{"npm", "pypi", "crates", "gopkg"}
	}

	subCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var docDomain string
	for _, eid := range candidates {
		le, exists := p.lookupByID[eid]
		if !exists || !le.Enabled() {
			continue
		}
		targetEco := engineIDToEcosystem(eid)
		res, err := le.Lookup(subCtx, engine.LookupRequest{
			Kind:      engine.LookupKindPackage,
			Target:    pkg,
			Ecosystem: targetEco,
			TimeoutMs: 2000,
			MaxChars:  4000,
		})
		if err != nil || res.Status != engine.LookupStatusOK {
			continue
		}
		if d := pickDocDomain(res); d != "" {
			docDomain = d
			break
		}
	}
	if docDomain == "" {
		return "", nil, nil
	}

	llmsEng, exists := p.lookupByID["llms_txt"]
	if !exists || !llmsEng.Enabled() {
		return docDomain, nil, nil
	}

	llmsStart := p.now()
	if p.sched != nil {
		if allowed, retryAfter := p.sched.Allow(llmsEng.ID()); !allowed {
			return docDomain, nil, &engine.Telemetry{
				Engine:      llmsEng.ID(),
				Tier:        llmsEng.Tier(),
				Status:      engine.StatusCooldownSkipped,
				RetryAfterS: int(math.Ceil(retryAfter.Seconds())),
				Reason:      "circuit or rate-limit cooldown",
			}
		}
		release, err := p.sched.Acquire(subCtx, llmsEng.ID(), llmsEng.Tier())
		if err != nil {
			releaseProbe(p.sched, llmsEng.ID())
			dur := p.now().Sub(llmsStart)
			return docDomain, nil, &engine.Telemetry{
				Engine:     llmsEng.ID(),
				Tier:       llmsEng.Tier(),
				Status:     classifyAcquireError(err),
				DurationMs: dur.Milliseconds(),
				Reason:     err.Error(),
			}
		}
		defer release()
	}

	llmsRes, err := llmsEng.Lookup(subCtx, engine.LookupRequest{
		Kind:      engine.LookupKindLLMsTxt,
		Target:    docDomain,
		TimeoutMs: 2000,
		MaxChars:  4000,
	})
	dur := p.now().Sub(llmsStart)
	if err != nil {
		if p.sched != nil {
			if isLocalRequestErr(err) {
				releaseProbe(p.sched, llmsEng.ID())
			} else {
				p.sched.RecordOutcome(llmsEng.ID(), classifyAcquireError(err), 0)
			}
		}
		return docDomain, nil, &engine.Telemetry{
			Engine:     llmsEng.ID(),
			Tier:       llmsEng.Tier(),
			Status:     classifyAcquireError(err),
			DurationMs: dur.Milliseconds(),
			Reason:     err.Error(),
		}
	}

	st := lookupToEngineStatus(llmsRes.Status)
	if p.sched != nil {
		p.sched.RecordOutcome(llmsEng.ID(), st, 0)
	}

	var llmsHits []engine.RawHit
	if llmsRes.Status == engine.LookupStatusOK && llmsRes.CanonicalURL != "" {
		title := llmsRes.Title
		if title == "" {
			title = docDomain + " llms.txt"
		}
		llmsHits = append(llmsHits, engine.RawHit{
			URL:         llmsRes.CanonicalURL,
			Title:       title,
			Snippet:     llmsRes.Summary,
			Vertical:    engine.VerticalDocs,
			License:     llmsRes.License,
			Attribution: llmsRes.Attribution,
			Structured:  llmsRes.Metadata,
		})
	}
	tel := &engine.Telemetry{
		Engine:      llmsEng.ID(),
		Tier:        llmsEng.Tier(),
		Status:      st,
		ResultCount: len(llmsHits),
		DurationMs:  dur.Milliseconds(),
		Reason:      llmsRes.Hint,
	}
	return docDomain, llmsHits, tel
}

func pickDocDomain(res engine.LookupResult) string {
	var docCandidates []string
	var homeCandidates []string
	for _, link := range res.Links {
		host := hostFromURL(link.URL)
		if host == "" {
			continue
		}
		label := strings.ToLower(link.Label)
		switch {
		case strings.Contains(label, "doc"):
			docCandidates = append(docCandidates, host)
		case strings.Contains(label, "home") || strings.Contains(label, "site"):
			homeCandidates = append(homeCandidates, host)
		}
	}
	for _, list := range [][]string{docCandidates, homeCandidates} {
		for _, h := range list {
			if !isRegistryHost(h) && !strings.EqualFold(h, "github.com") {
				return h
			}
		}
		for _, h := range list {
			if !isRegistryHost(h) {
				return h
			}
		}
	}
	if h := hostFromURL(res.CanonicalURL); h != "" && !isRegistryHost(h) {
		return h
	}
	return ""
}

func hostFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func isRegistryHost(host string) bool {
	switch host {
	case "www.npmjs.com", "npmjs.com", "pypi.org", "crates.io", "pkg.go.dev":
		return true
	default:
		return false
	}
}

func computeVerdict(telemetry []engine.Telemetry, resultCount int) (verdict engine.Verdict, singleEngineEmpty bool) {
	var succeeded, withResults, failed int
	for _, t := range telemetry {
		switch t.Status {
		case engine.StatusOK:
			succeeded++
			withResults++
		case engine.StatusEmpty:
			succeeded++
		case engine.StatusCooldownSkipped, engine.StatusDisabled:
			// Cooldown-skipped engines do not downgrade VerdictOK to VerdictPartial (M3).
		default:
			failed++
		}
	}

	if succeeded >= 1 && failed == 0 {
		singleEmpty := succeeded == 1 && withResults == 0 && resultCount == 0
		return engine.VerdictOK, singleEmpty
	}
	if succeeded >= 1 && failed >= 1 {
		return engine.VerdictPartial, false
	}
	return engine.VerdictUnavailable, false
}

func (p *Pipeline) cacheTTLForResult(verdict engine.Verdict, telemetry []engine.Telemetry) time.Duration {
	if verdict == engine.VerdictUnavailable {
		return 0
	}
	tierAOnly := true
	anySucceeded := false
	for _, t := range telemetry {
		if t.Status == engine.StatusOK || t.Status == engine.StatusEmpty {
			anySucceeded = true
			if t.Tier != engine.TierA {
				tierAOnly = false
			}
		}
	}
	baseTTL := p.cfg.CacheTTLWeb
	if baseTTL <= 0 {
		baseTTL = 5 * time.Minute
	}
	if anySucceeded && tierAOnly && p.cfg.CacheTTLVertical > 0 {
		baseTTL = p.cfg.CacheTTLVertical
	}
	if verdict == engine.VerdictPartial && baseTTL > 60*time.Second {
		return 60 * time.Second
	}
	return baseTTL
}

// SearchBatch executes up to 10 queries concurrently (max 4 in flight) with Scrape-aligned spillToFiles.
func (p *Pipeline) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	start := p.now()
	if err := req.ApplyDefaults(false); err != nil {
		return engine.BatchResult{}, err
	}

	bctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMs)*time.Millisecond)
	defer cancel()

	items := make([]engine.BatchItemResult, len(req.Queries))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup

	for i, item := range req.Queries {
		wg.Add(1)
		go func(idx int, bq engine.BatchQueryItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			q := mergeBatchQuery(req, bq)
			sr, err := p.search(bctx, q, true)
			if err != nil {
				code := string(serr.CodeInternal)
				if c, ok := serr.CodeOf(err); ok {
					code = string(c)
				}
				items[idx] = engine.BatchItemResult{
					Index:     idx,
					Query:     bq.Query,
					Status:    engine.VerdictUnavailable,
					Error:     err.Error(),
					ErrorCode: code,
				}
				return
			}
			items[idx] = engine.BatchItemResult{
				Index:        idx,
				Query:        bq.Query,
				Status:       sr.Status,
				Results:      sr.Results,
				Engines:      sr.Engines,
				TotalResults: len(sr.Results),
				CacheHit:     sr.CacheHit,
			}
		}(i, item)
	}
	wg.Wait()

	var succeeded, partial, failed int
	for _, it := range items {
		switch it.Status {
		case engine.VerdictOK:
			succeeded++
		case engine.VerdictPartial:
			partial++
		default:
			failed++
		}
	}

	res := engine.BatchResult{
		Items:      items,
		Succeeded:  succeeded,
		Partial:    partial,
		Failed:     failed,
		DurationMs: p.now().Sub(start).Milliseconds(),
	}

	if serializedLen(&res) > req.MaxTotalChars {
		if req.SpillToFiles != nil && *req.SpillToFiles {
			if err := spillBatchToFiles(&res, p.cfg.SpillDir, p.cfg.SpillRetention, p.cfg.SpillMaxBytes, p.now()); err != nil {
				return engine.BatchResult{}, err
			}
		}
		trimBatchToBudget(&res, req.MaxTotalChars)
	}

	return res, nil
}

func mergeBatchQuery(req engine.BatchRequest, item engine.BatchQueryItem) engine.Query {
	v := item.Vertical
	if v == "" {
		v = req.Vertical
	}
	mr := item.MaxResults
	if mr == 0 {
		mr = req.MaxResults
	}
	tr := item.TimeRange
	if tr == "" {
		tr = req.TimeRange
	}
	incDom := item.IncludeDomains
	if len(incDom) == 0 {
		incDom = req.IncludeDomains
	}
	excDom := item.ExcludeDomains
	if len(excDom) == 0 {
		excDom = req.ExcludeDomains
	}
	incEng := item.IncludeEngines
	if len(incEng) == 0 {
		incEng = req.IncludeEngines
	}
	excEng := item.ExcludeEngines
	if len(excEng) == 0 {
		excEng = req.ExcludeEngines
	}
	timeoutMs := req.TimeoutMs
	if timeoutMs > 30000 {
		timeoutMs = 30000
	}
	return engine.Query{
		Query:          item.Query,
		Vertical:       v,
		MaxResults:     mr,
		TimeRange:      tr,
		IncludeDomains: incDom,
		ExcludeDomains: excDom,
		IncludeEngines: incEng,
		ExcludeEngines: excEng,
		TimeoutMs:      timeoutMs,
		NoCache:        req.NoCache,
	}
}

// Lookup executes a direct primary-source entity lookup with conditional OK-only caching.
func (p *Pipeline) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	start := p.now()
	if err := req.ApplyDefaults(); err != nil {
		return engine.LookupResult{}, err
	}

	cacheKey := lookupCacheKey(req)
	if !req.NoCache && p.cache != nil {
		if val, age, ok := p.cache.Get(cacheKey); ok {
			if cached, ok := val.(engine.LookupResult); ok {
				cloned := cloneLookupResult(cached)
				cloned.CacheHit = true
				cloned.AgeMs = age.Milliseconds()
				if p.metrics != nil {
					p.metrics.RecordLookup(req.Kind, cloned.Status, p.now().Sub(start), true)
				}
				return cloned, nil
			}
		}
	}

	tctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMs)*time.Millisecond)
	defer cancel()

	candidates := p.lookupCandidates(req)
	var finalRes engine.LookupResult
	var lastErr error
	var lastLocalErr error
	foundEngine := false

	for _, id := range candidates {
		le, ok := p.lookupByID[id]
		if !ok || !le.Enabled() {
			continue
		}
		foundEngine = true
		if p.sched != nil {
			if allowed, _ := p.sched.Allow(le.ID()); !allowed {
				continue
			}
			release, err := p.sched.Acquire(tctx, le.ID(), le.Tier())
			if err != nil {
				releaseProbe(p.sched, le.ID())
				lastErr = err
				continue
			}
			res, err := le.Lookup(tctx, req)
			release()
			if err != nil {
				if isLocalRequestErr(err) {
					releaseProbe(p.sched, le.ID())
					lastLocalErr = err
					continue
				}
				lastErr = err
				p.sched.RecordOutcome(le.ID(), classifyAcquireError(err), 0)
				continue
			}
			p.sched.RecordOutcome(le.ID(), lookupToEngineStatus(res.Status), 0)
			finalRes = res
		} else {
			res, err := le.Lookup(tctx, req)
			if err != nil {
				if isLocalRequestErr(err) {
					lastLocalErr = err
					continue
				}
				lastErr = err
				continue
			}
			finalRes = res
		}

		if finalRes.Status == engine.LookupStatusOK || len(candidates) == 1 {
			break
		}
	}

	dur := p.now().Sub(start)
	if !foundEngine {
		src := ""
		if len(candidates) > 0 {
			src = candidates[0]
		}
		finalRes = engine.LookupResult{
			Status:       engine.LookupStatusUnavailable,
			Kind:         req.Kind,
			Target:       req.Target,
			SourceEngine: src,
			Hint:         "no enabled lookup engine available for " + string(req.Kind),
			DurationMs:   dur.Milliseconds(),
		}
	} else if finalRes.Status == "" {
		if lastErr == nil && lastLocalErr != nil {
			return engine.LookupResult{}, lastLocalErr
		}
		src := ""
		if len(candidates) > 0 {
			src = candidates[0]
		}
		hint := "lookup engine unavailable"
		if lastErr != nil {
			hint = lastErr.Error()
		}
		finalRes = engine.LookupResult{
			Status:       engine.LookupStatusUnavailable,
			Kind:         req.Kind,
			Target:       req.Target,
			SourceEngine: src,
			Hint:         hint,
			DurationMs:   dur.Milliseconds(),
		}
	}

	if finalRes.Summary != "" && req.MaxChars > 0 {
		finalRes.Summary = trimRunes(finalRes.Summary, req.MaxChars)
	}
	if finalRes.DurationMs == 0 {
		finalRes.DurationMs = dur.Milliseconds()
	}

	if p.cache != nil && !req.NoCache && finalRes.Status == engine.LookupStatusOK {
		ttl := p.cfg.CacheTTLVertical
		if ttl <= 0 {
			ttl = 15 * time.Minute
		}
		p.cache.Set(cacheKey, cloneLookupResult(finalRes), ttl, int64(serializedLen(finalRes)))
	}
	if p.metrics != nil {
		p.metrics.RecordLookup(req.Kind, finalRes.Status, dur, false)
	}
	return cloneLookupResult(finalRes), nil
}

func (p *Pipeline) lookupCandidates(req engine.LookupRequest) []string {
	switch req.Kind {
	case engine.LookupKindPackage:
		return []string{ecosystemToEngineID(req.Ecosystem)}
	case engine.LookupKindRepo:
		return []string{"github"}
	case engine.LookupKindPaper:
		t := strings.TrimSpace(req.Target)
		switch {
		case paperArxivRegex.MatchString(t):
			return []string{"arxiv"}
		case paperDOIRegex.MatchString(t):
			return []string{"crossref", "openalex"}
		default:
			return []string{"openalex", "crossref", "arxiv"}
		}
	case engine.LookupKindWiki:
		return []string{"wikipedia"}
	case engine.LookupKindLLMsTxt:
		return []string{"llms_txt"}
	default:
		return nil
	}
}

// Engines returns deterministic engine status, live circuit states, and read-only sibling detection.
func (p *Pipeline) Engines(_ context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	if vertical != "" && !engine.ValidVertical(vertical) {
		return engine.EnginesResult{}, serr.New(serr.CodeInvalidRequest, "invalid vertical: "+string(vertical))
	}

	list := make([]engine.Info, 0, len(p.engines))
	for _, e := range p.engines {
		if e == nil {
			continue
		}
		if vertical != "" && vertical != engine.VerticalAuto && !engineHasVertical(e, vertical) {
			continue
		}
		_, supportsLookup := e.(engine.LookupEngine)
		circuitState := "closed"
		var cooldownMs int64
		if p.sched != nil {
			ci := p.sched.Circuit(e.ID())
			if ci.State != "" {
				circuitState = ci.State
			}
			if ci.CooldownRemaining > 0 {
				cooldownMs = ci.CooldownRemaining.Milliseconds()
			}
		}
		list = append(list, engine.Info{
			ID:                  e.ID(),
			Tier:                e.Tier(),
			Verticals:           append([]engine.Vertical(nil), e.Verticals()...),
			SupportsSearch:      e.SupportsSearch(),
			SupportsLookup:      supportsLookup,
			Enabled:             e.Enabled(),
			RequiresKey:         e.RequiresKey(),
			KeyConfigured:       e.KeyConfigured(),
			KeySource:           e.KeySource(),
			CircuitState:        circuitState,
			CooldownRemainingMs: cooldownMs,
			DefaultLicense:      e.DefaultLicense(),
			RateLimit:           e.RateLimitDesc(),
		})
	}

	sort.Slice(list, func(i, j int) bool {
		if list[i].Tier != list[j].Tier {
			return list[i].Tier < list[j].Tier
		}
		return list[i].ID < list[j].ID
	})

	_, scrapeErr := p.lookPath(brand.ProductScrape.Binary)
	_, focusErr := p.lookPath(brand.ProductFocus.Binary)
	_, trackErr := p.lookPath(brand.ProductTrack.Binary)

	var hints []string
	if vertical == "" || vertical == engine.VerticalAuto || vertical == engine.VerticalWeb {
		ddgCooled := false
		searxngReady := false
		for _, e := range p.engines {
			if e == nil {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(e.ID()))
			if id == "ddg" && p.sched != nil {
				ci := p.sched.Circuit(e.ID())
				if !strings.EqualFold(ci.State, "closed") && ci.State != "" || ci.CooldownRemaining > 0 {
					ddgCooled = true
				}
			}
			if id == "searxng" && (e.Enabled() || e.KeyConfigured()) {
				searxngReady = true
			}
		}
		if ddgCooled && !searxngReady {
			hints = append(hints, ddgCooldownHint)
		}
	}

	return engine.EnginesResult{
		Engines: list,
		Siblings: engine.SiblingStatus{
			ScrapeDetected: scrapeErr == nil,
			FocusDetected:  focusErr == nil,
			TrackDetected:  trackErr == nil,
		},
		EgressMode:   string(p.cfg.Egress),
		CacheEnabled: p.cache != nil && p.cfg.CacheMB > 0,
		Version:      version.Version,
		Hints:        hints,
	}, nil
}

// Readiness computes live tier health counts and security fingerprint metadata (M5).
func (p *Pipeline) Readiness(_ context.Context) engine.ReadinessInfo {
	var tierA, tierB, tierC int
	for _, e := range p.engines {
		if e == nil || !e.Enabled() {
			continue
		}
		if p.sched != nil {
			ci := p.sched.Circuit(e.ID())
			if strings.EqualFold(ci.State, "open") {
				continue
			}
		}
		switch e.Tier() {
		case engine.TierA:
			tierA++
		case engine.TierB:
			tierB++
		case engine.TierC:
			tierC++
		}
	}
	return engine.ReadinessInfo{
		Ready:                  tierA+tierB+tierC > 0,
		Version:                version.Version,
		EgressMode:             string(p.cfg.Egress),
		AllowPrivate:           p.cfg.AllowPrivate,
		CredentialsFingerprint: p.cfg.SecurityFingerprint(),
		HealthyTierA:           tierA,
		HealthyTierB:           tierB,
		HealthyTierC:           tierC,
		AutoStarted:            p.cfg.AutoStarted,
	}
}

func validateSearchFilters(q engine.Query, byID map[string]engine.Engine) error {
	for _, dom := range append(append([]string(nil), q.IncludeDomains...), q.ExcludeDomains...) {
		d := strings.TrimSpace(dom)
		if d == "" || strings.Contains(d, "://") || strings.ContainsAny(d, " \t\n/") {
			return serr.New(serr.CodeInvalidFilter, fmt.Sprintf("invalid domain filter %q", dom))
		}
	}
	incSet := make(map[string]bool, len(q.IncludeEngines))
	for _, raw := range q.IncludeEngines {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" {
			return serr.New(serr.CodeInvalidFilter, "empty engine ID in includeEngines")
		}
		if len(byID) > 0 {
			if _, ok := byID[id]; !ok {
				return serr.New(serr.CodeInvalidFilter, "unknown engine ID: "+raw)
			}
		}
		incSet[id] = true
	}
	for _, raw := range q.ExcludeEngines {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" {
			return serr.New(serr.CodeInvalidFilter, "empty engine ID in excludeEngines")
		}
		if len(byID) > 0 {
			if _, ok := byID[id]; !ok {
				return serr.New(serr.CodeInvalidFilter, "unknown engine ID: "+raw)
			}
		}
		if incSet[id] {
			return serr.New(serr.CodeInvalidFilter, "contradictory includeEngines and excludeEngines for "+raw)
		}
	}
	return nil
}

func searchCacheKey(q engine.Query) string {
	payload, _ := json.Marshal(struct {
		Q       string            `json:"q"`
		V       engine.Vertical   `json:"v"`
		MR      int               `json:"mr"`
		TR      engine.TimeRange  `json:"tr"`
		IncD    []string          `json:"id,omitempty"`
		ExcD    []string          `json:"ed,omitempty"`
		IncE    []string          `json:"ie,omitempty"`
		ExcE    []string          `json:"ee,omitempty"`
		Lang    string            `json:"l,omitempty"`
		Reg     string            `json:"r,omitempty"`
		Safe    engine.SafeSearch `json:"s"`
		MaxSnip int               `json:"ms"`
		MaxResp int               `json:"mx"`
	}{
		Q:       strings.ToLower(strings.TrimSpace(q.Query)),
		V:       q.Vertical,
		MR:      q.MaxResults,
		TR:      q.TimeRange,
		IncD:    normalizeSorted(q.IncludeDomains),
		ExcD:    normalizeSorted(q.ExcludeDomains),
		IncE:    normalizeSorted(q.IncludeEngines),
		ExcE:    normalizeSorted(q.ExcludeEngines),
		Lang:    strings.ToLower(strings.TrimSpace(q.Language)),
		Reg:     strings.ToLower(strings.TrimSpace(q.Region)),
		Safe:    q.SafeSearch,
		MaxSnip: q.MaxSnippetChars,
		MaxResp: q.MaxResponseChars,
	})
	sum := sha256.Sum256(payload)
	return "search:" + hex.EncodeToString(sum[:])
}

func lookupCacheKey(req engine.LookupRequest) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", req.Kind, req.Ecosystem, strings.TrimSpace(req.Target), req.MaxChars)))
	return "lookup:" + hex.EncodeToString(sum[:])
}

func normalizeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if n := strings.ToLower(strings.TrimSpace(s)); n != "" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func ecosystemToEngineID(eco string) string {
	switch strings.ToLower(eco) {
	case "npm":
		return "npm"
	case "pypi":
		return "pypi"
	case "cargo":
		return "crates"
	case "go":
		return "gopkg"
	default:
		return eco
	}
}

func engineIDToEcosystem(id string) string {
	switch id {
	case "crates":
		return "cargo"
	case "gopkg":
		return "go"
	default:
		return id
	}
}

func engineHasVertical(e engine.Engine, v engine.Vertical) bool {
	for _, ev := range e.Verticals() {
		if ev == v {
			return true
		}
	}
	return false
}

func classifyAcquireError(err error) engine.Status {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return engine.StatusTimeout
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeUpstreamTimeout:
			return engine.StatusTimeout
		case serr.CodeQueueTimeout, serr.CodeRateLimited:
			return engine.StatusRateLimited
		}
	}
	return engine.StatusError
}

func lookupToEngineStatus(st engine.LookupStatus) engine.Status {
	switch st {
	case engine.LookupStatusOK:
		return engine.StatusOK
	case engine.LookupStatusNotFound:
		return engine.StatusEmpty
	default:
		return engine.StatusError
	}
}

// rateWaiter is optionally implemented by schedulers that can hand out one rate-limit token
// without a concurrency slot (scheduler.Scheduler.WaitRate).
type rateWaiter interface {
	WaitRate(ctx context.Context, engineID string) error
}

// retryCoreKeywords re-runs an empty response from a conjunctive engine once with the
// query's core keywords. GitHub, Stack Exchange, HN and Mwmbl require every term, so a
// natural-language query such as "liquid fill scroll animation react component mobile"
// matches nothing while "liquid fill scroll" matches. Any non-empty retry outcome,
// including a failure, replaces the original so circuits learn real upstream state.
func (p *Pipeline) retryCoreKeywords(ctx context.Context, q engine.Query, e engine.Engine, resp engine.Response) engine.Response {
	if resp.Status != engine.StatusEmpty || ctx.Err() != nil {
		return resp
	}
	ce, ok := e.(engine.ConjunctiveEngine)
	if !ok || !ce.ConjunctiveMatch() {
		return resp
	}
	core, ok := coreKeywords(q.Query)
	if !ok {
		return resp
	}
	if rw, ok := p.sched.(rateWaiter); ok {
		if err := rw.WaitRate(ctx, e.ID()); err != nil {
			return resp
		}
	}
	retryQ := q
	retryQ.Query = core
	retry := e.Search(ctx, retryQ)
	if retry.Status == engine.StatusEmpty {
		resp.Reason = joinReason(resp.Reason, "also empty with core keywords \""+core+"\"")
		resp.Duration += retry.Duration
		return resp
	}
	retry.Duration += resp.Duration
	retry.Reason = joinReason("retried with core keywords \""+core+"\"", retry.Reason)
	return retry
}

func joinReason(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "; " + b
	}
}

type probeReleaser interface {
	ReleaseProbe(engineID string)
}

type cooldownError interface {
	error
	CooldownRetryAfter() time.Duration
}

func releaseProbe(sched engine.Scheduler, engineID string) {
	if sched == nil {
		return
	}
	if pr, ok := sched.(probeReleaser); ok {
		pr.ReleaseProbe(engineID)
	}
}

func isLocalRequestErr(err error) bool {
	code, ok := serr.CodeOf(err)
	if !ok {
		return false
	}
	switch code {
	case serr.CodeInvalidRequest, serr.CodeInvalidFilter, serr.CodeInvalidURL:
		return true
	default:
		return false
	}
}

func cloneSearchResult(in engine.SearchResult) engine.SearchResult {
	out := in
	if in.Routing.SelectedEngines != nil {
		out.Routing.SelectedEngines = append([]string(nil), in.Routing.SelectedEngines...)
	}
	if in.Engines != nil {
		out.Engines = append([]engine.Telemetry(nil), in.Engines...)
	}
	if in.Results != nil {
		out.Results = make([]engine.ResultItem, len(in.Results))
		for i, item := range in.Results {
			cp := item
			if item.Sources != nil {
				cp.Sources = append([]engine.SourceAttribution(nil), item.Sources...)
			}
			if item.Structured != nil {
				cp.Structured = cloneMap(item.Structured)
			}
			out.Results[i] = cp
		}
	}
	return out
}

func cloneLookupResult(in engine.LookupResult) engine.LookupResult {
	out := in
	if in.Links != nil {
		out.Links = append([]engine.LookupLink(nil), in.Links...)
	}
	if in.Metadata != nil {
		out.Metadata = cloneMap(in.Metadata)
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(val any) any {
	switch v := val.(type) {
	case map[string]any:
		return cloneMap(v)
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = cloneAny(elem)
		}
		return out
	case []string:
		return append([]string(nil), v...)
	case []int:
		return append([]int(nil), v...)
	case []float64:
		return append([]float64(nil), v...)
	default:
		return val
	}
}
