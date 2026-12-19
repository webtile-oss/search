// Package scheduler coordinates split web/vertical FIFO concurrency semaphores,
// per-engine token-bucket rate limiters, Retry-After cooldowns, exponential-backoff
// circuit breakers, and cancel-safe singleflight coalescing.
package scheduler

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
	"golang.org/x/time/rate"
)

const (
	defaultMaxWeb        = 12
	defaultMaxVertical   = 16
	defaultMaxPerEngine  = 2
	defaultFailureThresh = 3
	maxBackoff           = 30 * time.Minute
	probeSafetyExpiry    = 60 * time.Second
	circuitStateClosed   = "closed"
	circuitStateOpen     = "open"
	circuitStateHalfOpen = "half_open"
)

var backoffLadder = []time.Duration{
	30 * time.Second,
	60 * time.Second,
	120 * time.Second,
	300 * time.Second,
	600 * time.Second,
	1200 * time.Second,
	1800 * time.Second,
}

// blockedBackoffLadder escalates cooldowns for engines answering with bot challenges.
// Challenges such as DuckDuckGo's HTTP 202 anomaly page last hours, so the ladder climbs
// to maxBlockedBackoff instead of stopping at the generic 30-minute cap.
var blockedBackoffLadder = []time.Duration{
	3 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	maxBlockedBackoff,
}

// maxBlockedBackoff caps blocked-engine cooldowns (StatusBlocked only).
const maxBlockedBackoff = 6 * time.Hour

// CooldownError is returned by Acquire when an engine is already in circuit-breaker
// or Retry-After cooldown (for example after tripping while a caller was queued).
type CooldownError struct {
	EngineID   string
	RetryAfter time.Duration
}

// Error implements error.
func (e *CooldownError) Error() string {
	return "circuit or rate-limit cooldown"
}

// CooldownRetryAfter returns the remaining cooldown duration for callers inspecting cooldown errors.
func (e *CooldownError) CooldownRetryAfter() time.Duration {
	return e.RetryAfter
}

// Option configures optional Scheduler behavior (clock, jitter, failure threshold, metrics).
type Option func(*Scheduler)

// WithNow overrides the clock used for cooldowns and rate limiting.
func WithNow(now func() time.Time) Option {
	return func(s *Scheduler) {
		if now != nil {
			s.now = now
		}
	}
}

// WithJitter overrides the backoff jitter function.
func WithJitter(fn func(base time.Duration) time.Duration) Option {
	return func(s *Scheduler) {
		if fn != nil {
			s.jitter = fn
		}
	}
}

// WithFailureThreshold overrides the consecutive-failure count required to open a circuit.
func WithFailureThreshold(n int) Option {
	return func(s *Scheduler) {
		if n > 0 {
			s.failureThreshold = n
		}
	}
}

// WithMetrics wires an optional MetricsRecorder for circuit state transitions.
func WithMetrics(m engine.MetricsRecorder) Option {
	return func(s *Scheduler) {
		s.metrics = m
	}
}

type waiter struct {
	prev, next *waiter
	list       *waitList
	ready      chan struct{}
	granted    bool
}

func (w *waiter) grant() {
	w.granted = true
	close(w.ready)
}

type waitList struct {
	head, tail *waiter
	size       int
}

func (l *waitList) pushBack(w *waiter) {
	w.list = l
	w.prev = l.tail
	w.next = nil
	if l.tail != nil {
		l.tail.next = w
	} else {
		l.head = w
	}
	l.tail = w
	l.size++
}

func (l *waitList) popFront() *waiter {
	w := l.head
	if w != nil {
		l.remove(w)
	}
	return w
}

func (l *waitList) remove(w *waiter) {
	if w.list != l {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		l.head = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		l.tail = w.prev
	}
	w.prev, w.next, w.list = nil, nil, nil
	l.size--
}

type fifoSem struct {
	mu       sync.Mutex
	capacity int
	active   int
	waiters  waitList
}

func newFIFOSem(capacity int) *fifoSem {
	if capacity < 1 {
		capacity = 1
	}
	return &fifoSem{capacity: capacity}
}

func (s *fifoSem) setCapacity(capacity int) {
	if capacity < 1 {
		capacity = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capacity = capacity
	for s.active < s.capacity && s.waiters.size > 0 {
		w := s.waiters.popFront()
		s.active++
		w.grant()
	}
}

func (s *fifoSem) stats() (active, capacity, queued int) {
	s.mu.Lock()
	active, capacity, queued = s.active, s.capacity, s.waiters.size
	s.mu.Unlock()
	return active, capacity, queued
}

func (s *fifoSem) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return serr.Wrap(serr.CodeQueueTimeout, "scheduler queue timeout", err)
	}

	s.mu.Lock()
	if s.active < s.capacity && s.waiters.size == 0 {
		s.active++
		s.mu.Unlock()
		return nil
	}
	w := &waiter{ready: make(chan struct{})}
	s.waiters.pushBack(w)
	s.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		if w.granted {
			s.releaseLocked()
		} else {
			s.waiters.remove(w)
		}
		s.mu.Unlock()
		return serr.Wrap(serr.CodeQueueTimeout, "scheduler queue timeout", ctx.Err())
	}
}

func (s *fifoSem) release() {
	s.mu.Lock()
	s.releaseLocked()
	s.mu.Unlock()
}

func (s *fifoSem) releaseLocked() {
	if s.active <= s.capacity {
		if w := s.waiters.popFront(); w != nil {
			w.grant()
			return
		}
	}
	if s.active > 0 {
		s.active--
	}
}

type engineState struct {
	sem                 *fifoSem
	limiter             *rate.Limiter
	failureThreshold    int
	timeoutOpenCooldown time.Duration
	state               string
	consecutiveFailures int
	backoffLevel        int
	blockedLevel        int
	openUntil           time.Time
	retryUntil          time.Time
	probeInFlight       bool
	probeStartedAt      time.Time
}

type flightCall struct {
	done   chan struct{}
	refs   int
	cancel context.CancelFunc
	val    any
	err    error
}

// Scheduler implements engine.Scheduler with split web/vertical FIFO semaphores,
// per-engine concurrency and rate limits, Retry-After cooldowns, circuit breakers,
// and cancel-safe singleflight coalescing.
type Scheduler struct {
	webSem              *fifoSem
	verticalSem         *fifoSem
	defaultMaxPerEngine int
	failureThreshold    int
	now                 func() time.Time
	jitter              func(base time.Duration) time.Duration
	metrics             engine.MetricsRecorder
	blockStatePath      string

	mu      sync.Mutex
	engines map[string]*engineState

	sfMu    sync.Mutex
	flights map[string]*flightCall
}

var _ engine.Scheduler = (*Scheduler)(nil)

// New creates a Scheduler with maxWeb (Tier B/C), maxVertical (Tier A), and defaultMaxPerEngine
// concurrency limits.
func New(maxWeb, maxVertical, defaultMaxPerEngine int, opts ...Option) *Scheduler {
	if maxWeb <= 0 {
		maxWeb = defaultMaxWeb
	}
	if maxVertical <= 0 {
		maxVertical = defaultMaxVertical
	}
	if defaultMaxPerEngine <= 0 {
		defaultMaxPerEngine = defaultMaxPerEngineConst()
	}

	s := &Scheduler{
		webSem:              newFIFOSem(maxWeb),
		verticalSem:         newFIFOSem(maxVertical),
		defaultMaxPerEngine: defaultMaxPerEngine,
		failureThreshold:    defaultFailureThresh,
		now:                 time.Now,
		jitter:              defaultJitter,
		engines:             make(map[string]*engineState),
		flights:             make(map[string]*flightCall),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	s.loadBlockStateLocked()
	return s
}

func defaultMaxPerEngineConst() int {
	return defaultMaxPerEngine
}

func defaultJitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	// +/- 15% jitter around base. Callers apply their own caps (maxBackoff or maxBlockedBackoff).
	factor := 0.85 + 0.30*rand.Float64() //nolint:gosec // Non-cryptographic backoff jitter.
	return time.Duration(float64(base) * factor)
}

// RegisterPolicy sets the per-engine concurrency limit, token-bucket rate limit,
// and optional circuit-breaker overrides.
func (s *Scheduler) RegisterPolicy(engineID string, policy engine.RateLimitPolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()

	es := s.engineLocked(engineID)
	if policy.MaxConcurrency > 0 {
		es.sem.setCapacity(policy.MaxConcurrency)
	}
	if policy.RequestsPerSecond > 0 {
		burst := max(policy.Burst, 1)
		es.limiter = rate.NewLimiter(rate.Limit(policy.RequestsPerSecond), burst)
	} else {
		es.limiter = nil
	}
	if policy.FailureThreshold > 0 {
		es.failureThreshold = policy.FailureThreshold
	} else {
		es.failureThreshold = 0
	}
	if policy.TimeoutOpenCooldown > 0 {
		es.timeoutOpenCooldown = min(policy.TimeoutOpenCooldown, maxBackoff)
	} else {
		es.timeoutOpenCooldown = 0
	}
}

// Acquire blocks in FIFO order until the per-engine concurrency semaphore, per-engine token bucket,
// and tier semaphore (verticalSem for TierA; webSem for TierB/TierC) grant permission, or ctx expires.
// If the engine enters cooldown before or while queued, Acquire returns *CooldownError immediately
// without waiting on the rate limiter.
func (s *Scheduler) Acquire(ctx context.Context, engineID string, tier engine.Tier) (func(), error) {
	if rem, cooled := s.cooldownRemaining(engineID); cooled {
		return nil, &CooldownError{EngineID: engineID, RetryAfter: rem}
	}

	es := s.engineState(engineID)
	// Fast-fail hopeless FIFO queue pileups on strict-rate engines (e.g. unauth github 10 req/min
	// or arxiv 1 req/3s) so fallback/rescue starts immediately instead of sleeping until timeout.
	if dl, ok := ctx.Deadline(); ok {
		s.mu.Lock()
		lim := es.limiter
		s.mu.Unlock()
		if lim != nil {
			rps := float64(lim.Limit())
			// Restrict fast-fail queue shedding to ultra-slow engines (< 0.5 req/s, e.g. unauth
			// github 10/min and arxiv 1/3s) so 1 req/s engines like crossref and mwmbl still pace cleanly.
			if rps > 0 && rps < 0.5 {
				active, capSem, queued := es.sem.stats()
				if active >= capSem && queued > 0 {
					estWait := time.Duration(float64(queued) / rps * float64(time.Second))
					if rem := time.Until(dl); rem <= 0 || estWait >= rem-400*time.Millisecond {
						return nil, serr.Wrap(serr.CodeQueueTimeout, "scheduler queue wait exceeds request deadline for "+engineID, context.DeadlineExceeded)
					}
				}
			}
		}
	}
	if err := es.sem.acquire(ctx); err != nil {
		return nil, err
	}

	if rem, cooled := s.cooldownRemaining(engineID); cooled {
		es.sem.release()
		return nil, &CooldownError{EngineID: engineID, RetryAfter: rem}
	}

	if err := s.waitRateLimit(ctx, engineID); err != nil {
		es.sem.release()
		return nil, err
	}

	if rem, cooled := s.cooldownRemaining(engineID); cooled {
		es.sem.release()
		return nil, &CooldownError{EngineID: engineID, RetryAfter: rem}
	}

	tierSem := s.tierSemaphore(tier)
	if err := tierSem.acquire(ctx); err != nil {
		es.sem.release()
		return nil, err
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			tierSem.release()
			es.sem.release()
		})
	}, nil
}

func (s *Scheduler) cooldownRemaining(engineID string) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	es := s.engineLocked(engineID)
	if es.state == circuitStateOpen && now.Before(es.openUntil) {
		rem := es.openUntil.Sub(now)
		if es.retryUntil.After(es.openUntil) {
			rem = es.retryUntil.Sub(now)
		}
		return rem, true
	}
	if now.Before(es.retryUntil) {
		return es.retryUntil.Sub(now), true
	}
	return 0, false
}

// WaitRate waits for one token from engineID's rate limiter without taking a concurrency
// slot. Callers already holding a slot from Acquire use it before a follow-up request to
// the same upstream (for example a keyword-reduced retry).
func (s *Scheduler) WaitRate(ctx context.Context, engineID string) error {
	return s.waitRateLimit(ctx, engineID)
}

func (s *Scheduler) waitRateLimit(ctx context.Context, engineID string) error {
	s.mu.Lock()
	es := s.engineLocked(engineID)
	lim := es.limiter
	now := s.now()
	if lim == nil {
		s.mu.Unlock()
		return nil
	}
	res := lim.ReserveN(now, 1)
	if !res.OK() {
		s.mu.Unlock()
		return serr.New(serr.CodeQueueTimeout, "rate limiter rejected reservation for "+engineID)
	}
	delay := res.DelayFrom(now)
	s.mu.Unlock()

	if delay <= 0 {
		return nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay {
		s.mu.Lock()
		res.CancelAt(s.now())
		s.mu.Unlock()
		return serr.Wrap(serr.CodeQueueTimeout, "rate limit wait exceeds request deadline for "+engineID, context.DeadlineExceeded)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		res.CancelAt(s.now())
		s.mu.Unlock()
		return serr.Wrap(serr.CodeQueueTimeout, "rate limit wait canceled for "+engineID, ctx.Err())
	}
}

func (s *Scheduler) tierSemaphore(tier engine.Tier) *fifoSem {
	if tier == engine.TierA {
		return s.verticalSem
	}
	return s.webSem
}

// Allow checks circuit-breaker state and upstream Retry-After cooldown without blocking.
// Per-engine client-side token-bucket pacing is enforced smoothly in Acquire(ctx).
func (s *Scheduler) Allow(engineID string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	es := s.engineLocked(engineID)

	if es.state == circuitStateOpen {
		if now.Before(es.openUntil) {
			rem := es.openUntil.Sub(now)
			if es.retryUntil.After(es.openUntil) {
				rem = es.retryUntil.Sub(now)
			}
			return false, rem
		}
		es.state = circuitStateHalfOpen
		es.probeInFlight = false
		es.probeStartedAt = time.Time{}
		s.recordCircuitLocked(engineID, es.state)
	}
	if es.state == circuitStateHalfOpen && es.probeInFlight {
		if !es.probeStartedAt.IsZero() && !now.Before(es.probeStartedAt.Add(probeSafetyExpiry)) {
			es.probeInFlight = false
			es.probeStartedAt = time.Time{}
		} else {
			return false, time.Second
		}
	}
	if now.Before(es.retryUntil) {
		return false, es.retryUntil.Sub(now)
	}
	if es.state == circuitStateHalfOpen {
		es.probeInFlight = true
		es.probeStartedAt = now
	}
	return true, 0
}

// ReleaseProbe clears a half-open probe reservation without recording a failure (used when
// Acquire fails locally, the caller cancels, or a request fails local validation).
func (s *Scheduler) ReleaseProbe(engineID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	es := s.engineLocked(engineID)
	if es.state == circuitStateHalfOpen {
		es.probeInFlight = false
		es.probeStartedAt = time.Time{}
	}
}

// RecordOutcome updates the circuit breaker and Retry-After cooldown for engineID.
func (s *Scheduler) RecordOutcome(engineID string, status engine.Status, retryAfter time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	es := s.engineLocked(engineID)

	switch status {
	case engine.StatusOK, engine.StatusEmpty:
		wasBlocked := es.blockedLevel > 0
		es.consecutiveFailures = 0
		es.backoffLevel = 0
		es.blockedLevel = 0
		if wasBlocked {
			defer s.saveBlockStateLocked(engineID, es)
		}
		es.probeInFlight = false
		es.probeStartedAt = time.Time{}
		es.openUntil = time.Time{}
		if retryAfter > 0 {
			clamped := min(retryAfter, maxBackoff)
			if until := now.Add(clamped); until.After(es.retryUntil) {
				es.retryUntil = until
			}
		} else {
			es.retryUntil = time.Time{}
		}
		if es.state != circuitStateClosed {
			es.state = circuitStateClosed
			s.recordCircuitLocked(engineID, es.state)
		}

	case engine.StatusCooldownSkipped, engine.StatusDisabled:
		// Skipped/disabled engines do not alter circuit health.

	case engine.StatusBlocked:
		es.consecutiveFailures++
		var clamped time.Duration
		if retryAfter > 0 {
			clamped = min(retryAfter, maxBackoff)
			if until := now.Add(clamped); until.After(es.retryUntil) {
				es.retryUntil = until
			}
		}
		s.tripBlockedLocked(engineID, es, now, clamped)

	case engine.StatusRateLimited, engine.StatusParseDrift, engine.StatusTimeout, engine.StatusError:
		es.consecutiveFailures++
		if retryAfter > 0 {
			clamped := min(retryAfter, maxBackoff)
			if until := now.Add(clamped); until.After(es.retryUntil) {
				es.retryUntil = until
			}
			s.tripOpenLocked(engineID, es, now, clamped, 0)
			return
		}
		thresh := s.failureThresholdForLocked(es)
		if es.state == circuitStateHalfOpen || es.consecutiveFailures >= thresh {
			var minCooldown time.Duration
			if (status == engine.StatusTimeout || status == engine.StatusError) && es.timeoutOpenCooldown > 0 {
				minCooldown = es.timeoutOpenCooldown
			}
			s.tripOpenLocked(engineID, es, now, 0, minCooldown)
		}
	}
}

func (s *Scheduler) failureThresholdForLocked(es *engineState) int {
	if es.failureThreshold > 0 {
		return es.failureThreshold
	}
	return s.failureThreshold
}

func (s *Scheduler) tripBlockedLocked(engineID string, es *engineState, now time.Time, retryAfter time.Duration) {
	if es.state == circuitStateOpen && now.Before(es.openUntil) {
		if retryAfter > 0 {
			if until := now.Add(min(retryAfter, maxBackoff)); until.After(es.openUntil) {
				es.openUntil = until
			}
		}
		return
	}
	idx := min(es.blockedLevel, len(blockedBackoffLadder)-1)
	cooldown := min(s.jitter(blockedBackoffLadder[idx]), maxBlockedBackoff)
	if retryAfter > cooldown {
		cooldown = min(retryAfter, maxBlockedBackoff)
	}
	if es.blockedLevel < len(blockedBackoffLadder)-1 {
		es.blockedLevel++
	}
	s.openCircuitLocked(engineID, es, now, cooldown)
	s.saveBlockStateLocked(engineID, es)
}

func (s *Scheduler) tripOpenLocked(engineID string, es *engineState, now time.Time, retryAfter, minCooldown time.Duration) {
	thresh := s.failureThresholdForLocked(es)
	var cooldown time.Duration
	if retryAfter > 0 && es.state == circuitStateClosed && es.consecutiveFailures < thresh {
		cooldown = min(retryAfter, maxBackoff)
	} else {
		idx := min(es.backoffLevel, len(backoffLadder)-1)
		base := backoffLadder[idx]
		if minCooldown > base {
			base = minCooldown
			// Advance backoffLevel past minCooldown so subsequent half-open failures escalate cleanly.
			for next := idx; next < len(backoffLadder); next++ {
				if backoffLadder[next] >= minCooldown {
					idx = next
					break
				}
			}
		}
		cooldown = min(s.jitter(base), maxBackoff)
		if retryAfter > cooldown {
			cooldown = min(retryAfter, maxBackoff)
		}
		if idx < len(backoffLadder)-1 {
			es.backoffLevel = idx + 1
		} else {
			es.backoffLevel = len(backoffLadder) - 1
		}
	}
	s.openCircuitLocked(engineID, es, now, cooldown)
}

func (s *Scheduler) openCircuitLocked(engineID string, es *engineState, now time.Time, cooldown time.Duration) {
	es.state = circuitStateOpen
	es.probeInFlight = false
	es.probeStartedAt = time.Time{}
	until := now.Add(cooldown)
	if until.After(es.openUntil) {
		es.openUntil = until
	}
	if es.retryUntil.After(es.openUntil) {
		es.openUntil = es.retryUntil
	}
	s.recordCircuitLocked(engineID, es.state)
}

// Circuit returns the current circuit-breaker state and remaining cooldown for engineID.
func (s *Scheduler) Circuit(engineID string) engine.CircuitInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	es := s.engineLocked(engineID)
	maxUntil := es.openUntil
	if es.retryUntil.After(maxUntil) {
		maxUntil = es.retryUntil
	}
	var rem time.Duration
	if now.Before(maxUntil) {
		rem = maxUntil.Sub(now)
	}
	if es.state == circuitStateOpen {
		if now.Before(es.openUntil) {
			return engine.CircuitInfo{
				State:             circuitStateOpen,
				CooldownRemaining: rem,
			}
		}
		return engine.CircuitInfo{
			State:             circuitStateHalfOpen,
			CooldownRemaining: rem,
		}
	}
	return engine.CircuitInfo{
		State:             es.state,
		CooldownRemaining: rem,
	}
}

// DoSingleflight coalesces concurrent calls sharing key. Canceling one waiter's ctx does
// not cancel fn while other waiters remain; fn is canceled only when every waiter cancels.
func (s *Scheduler) DoSingleflight(ctx context.Context, key string, fn func(ctx context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	s.sfMu.Lock()
	call, ok := s.flights[key]
	if ok {
		call.refs++
	} else {
		flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &flightCall{
			done:   make(chan struct{}),
			refs:   1,
			cancel: cancel,
		}
		s.flights[key] = call
		go s.runFlight(flightCtx, key, call, fn)
	}
	s.sfMu.Unlock()

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		s.releaseFlight(key, call)
		return nil, ctx.Err()
	}
}

func (s *Scheduler) runFlight(ctx context.Context, key string, call *flightCall, fn func(ctx context.Context) (any, error)) {
	var (
		val any
		err error
	)
	defer func() {
		if r := recover(); r != nil {
			val = nil
			err = serr.New(serr.CodeInternal, fmt.Sprintf("singleflight panic: %v", r))
		}
		s.sfMu.Lock()
		if s.flights[key] == call {
			delete(s.flights, key)
		}
		call.val = val
		call.err = err
		s.sfMu.Unlock()

		call.cancel()
		close(call.done)
	}()

	val, err = fn(ctx)
}

func (s *Scheduler) releaseFlight(key string, call *flightCall) {
	s.sfMu.Lock()
	defer s.sfMu.Unlock()

	call.refs--
	if call.refs > 0 {
		return
	}
	if s.flights[key] == call {
		delete(s.flights, key)
	}
	call.cancel()
}

func (s *Scheduler) engineState(engineID string) *engineState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engineLocked(engineID)
}

func (s *Scheduler) engineLocked(engineID string) *engineState {
	es, ok := s.engines[engineID]
	if !ok {
		es = &engineState{
			sem:   newFIFOSem(s.defaultMaxPerEngine),
			state: circuitStateClosed,
		}
		s.engines[engineID] = es
	}
	return es
}

func (s *Scheduler) recordCircuitLocked(engineID, state string) {
	if s.metrics != nil {
		s.metrics.RecordCircuitState(engineID, state)
	}
}
