package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

func TestSplitWebAndVerticalIsolationAndQueueTimeout(t *testing.T) {
	s := New(1, 2, 2)

	// Exhaust the single web slot (TierB).
	relWeb, err := s.Acquire(context.Background(), "ddg", engine.TierB)
	if err != nil {
		t.Fatalf("Acquire web failed: %v", err)
	}

	// TierA vertical acquires must succeed immediately even while web is saturated.
	relVert, err := s.Acquire(context.Background(), "github", engine.TierA)
	if err != nil {
		t.Fatalf("Acquire vertical failed while web saturated: %v", err)
	}
	relVert()

	// Another TierC (web lane) request must queue and fail with CodeQueueTimeout.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = s.Acquire(ctx, "searxng", engine.TierC)
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeQueueTimeout {
		t.Fatalf("saturated web Acquire err = %v, want QUEUE_TIMEOUT", err)
	}

	relWeb()
	// Idempotent double-release must not corrupt semaphore.
	relWeb()

	relWeb2, err := s.Acquire(context.Background(), "searxng", engine.TierC)
	if err != nil {
		t.Fatalf("Acquire after release failed: %v", err)
	}
	relWeb2()
}

func TestPerEngineConcurrencyAndRateLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2, WithNow(func() time.Time { return now }))
	s.RegisterPolicy("arxiv", engine.RateLimitPolicy{
		MaxConcurrency:    1,
		RequestsPerSecond: 1.0 / 3.0,
		Burst:             1,
	})

	// First Acquire consumes burst token immediately.
	rel, err := s.Acquire(context.Background(), "arxiv", engine.TierA)
	if err != nil {
		t.Fatalf("first Acquire arxiv failed: %v", err)
	}
	// Concurrent second Acquire exceeds MaxConcurrency=1 -> QUEUE_TIMEOUT.
	ctxConc, cancelConc := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancelConc()
	_, err = s.Acquire(ctxConc, "arxiv", engine.TierA)
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeQueueTimeout {
		t.Fatalf("second concurrent arxiv Acquire err = %v, want QUEUE_TIMEOUT", err)
	}
	rel()

	// Immediately after release, token bucket requires 3s wait -> fails fast with QUEUE_TIMEOUT under 50ms deadline.
	ctxRate, cancelRate := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelRate()
	_, err = s.Acquire(ctxRate, "arxiv", engine.TierA)
	if code, ok := serr.CodeOf(err); !ok || code != serr.CodeQueueTimeout {
		t.Fatalf("rate-limited Acquire err = %v, want QUEUE_TIMEOUT", err)
	}

	// Advance clock 3s -> refill allows next Acquire cleanly.
	now = now.Add(3 * time.Second)
	rel2, err := s.Acquire(context.Background(), "arxiv", engine.TierA)
	if err != nil {
		t.Fatalf("Acquire after 3s refill failed: %v", err)
	}
	rel2()
}

func TestCircuitBreakerBackoffAndHalfOpenProbe(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2,
		WithNow(func() time.Time { return now }),
		WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	// 3 consecutive failures open the circuit for 30s.
	s.RecordOutcome("ddg", engine.StatusBlocked, 0)
	s.RecordOutcome("ddg", engine.StatusParseDrift, 0)
	if c := s.Circuit("ddg"); c.State != "closed" {
		t.Fatalf("state after 2 failures = %q, want closed", c.State)
	}
	s.RecordOutcome("ddg", engine.StatusError, 0)

	c := s.Circuit("ddg")
	if c.State != "open" || c.CooldownRemaining != 30*time.Second {
		t.Fatalf("circuit after 3rd failure = %+v, want open 30s", c)
	}
	if ok, retry := s.Allow("ddg"); ok || retry != 30*time.Second {
		t.Fatalf("Allow while open = (%v, %v), want (false, 30s)", ok, retry)
	}

	// Advance past 30s -> half_open single probe allowed.
	now = now.Add(30 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("first Allow in half_open should permit single probe")
	}
	if ok, _ := s.Allow("ddg"); ok {
		t.Fatal("second concurrent Allow in half_open must be denied")
	}

	// Probe fails -> escalates to 60s, then 120s, then 300s.
	s.RecordOutcome("ddg", engine.StatusBlocked, 0)
	if c := s.Circuit("ddg"); c.State != "open" || c.CooldownRemaining != 60*time.Second {
		t.Fatalf("circuit after half_open fail = %+v, want open 60s", c)
	}

	now = now.Add(60 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("probe after 60s should be allowed")
	}
	s.RecordOutcome("ddg", engine.StatusError, 0)
	if c := s.Circuit("ddg"); c.CooldownRemaining != 120*time.Second {
		t.Fatalf("circuit after 2nd half_open fail = %+v, want 120s", c)
	}

	now = now.Add(120 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("probe after 120s should be allowed")
	}
	s.RecordOutcome("ddg", engine.StatusError, 0)
	if c := s.Circuit("ddg"); c.CooldownRemaining != 300*time.Second {
		t.Fatalf("circuit after 3rd half_open fail = %+v, want 300s", c)
	}

	// Successful probe closes circuit and resets backoff level.
	now = now.Add(300 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("probe after 300s should be allowed")
	}
	s.RecordOutcome("ddg", engine.StatusOK, 0)
	if c := s.Circuit("ddg"); c.State != "closed" || c.CooldownRemaining != 0 {
		t.Fatalf("circuit after OK = %+v, want closed", c)
	}
}

func TestRetryAfterCooldown(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2,
		WithNow(func() time.Time { return now }),
		WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	s.RecordOutcome("stackexchange", engine.StatusRateLimited, 12*time.Second)
	c := s.Circuit("stackexchange")
	if c.State != "open" || c.CooldownRemaining != 12*time.Second {
		t.Fatalf("circuit = %+v, want open 12s", c)
	}
	if ok, retry := s.Allow("stackexchange"); ok || retry != 12*time.Second {
		t.Fatalf("Allow = (%v, %v), want (false, 12s)", ok, retry)
	}

	now = now.Add(12 * time.Second)
	if ok, _ := s.Allow("stackexchange"); !ok {
		t.Fatal("Allow after Retry-After should succeed")
	}
}

func TestDoSingleflightCancelSafety(t *testing.T) {
	s := New(4, 4, 2)

	started := make(chan struct{})
	release := make(chan struct{})
	var fnCalls atomic.Int32
	var fnCanceled atomic.Bool

	fn := func(ctx context.Context) (any, error) {
		fnCalls.Add(1)
		close(started)
		select {
		case <-release:
			return "shared-result", nil
		case <-ctx.Done():
			fnCanceled.Store(true)
			return nil, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	var wg sync.WaitGroup
	wg.Add(2)
	var err1, err2 error
	var val2 any

	go func() {
		defer wg.Done()
		_, err1 = s.DoSingleflight(ctx1, "k1", fn)
	}()

	<-started
	go func() {
		defer wg.Done()
		val2, err2 = s.DoSingleflight(ctx2, "k1", fn)
	}()

	// Let caller 2 attach before canceling caller 1.
	time.Sleep(15 * time.Millisecond)
	cancel1()

	time.Sleep(15 * time.Millisecond)
	if fnCanceled.Load() {
		t.Fatal("shared fn was canceled even though caller 2 is still waiting")
	}

	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("caller 1 err = %v, want context.Canceled", err1)
	}
	if err2 != nil || val2 != "shared-result" {
		t.Fatalf("caller 2 = (%v, %v), want (shared-result, nil)", val2, err2)
	}
	if fnCalls.Load() != 1 {
		t.Fatalf("fnCalls = %d, want 1", fnCalls.Load())
	}

	// When ALL waiters cancel, fn must be canceled.
	started2 := make(chan struct{})
	fnDone := make(chan struct{})
	fnCanceled.Store(false)
	ctx3, cancel3 := context.WithCancel(context.Background())
	var err3 error
	var wg2 sync.WaitGroup
	wg2.Add(1)
	go func() {
		defer wg2.Done()
		_, err3 = s.DoSingleflight(ctx3, "k2", func(ctx context.Context) (any, error) {
			defer close(fnDone)
			close(started2)
			<-ctx.Done()
			fnCanceled.Store(true)
			return nil, ctx.Err()
		})
	}()
	<-started2
	cancel3()
	wg2.Wait()
	select {
	case <-fnDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for shared fn to observe cancellation")
	}
	if !errors.Is(err3, context.Canceled) || !fnCanceled.Load() {
		t.Fatalf("all-cancel failed: err=%v fnCanceled=%v", err3, fnCanceled.Load())
	}
}

func TestHalfOpenProbeReleaseAndSafetyExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2,
		WithNow(func() time.Time { return now }),
		WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	// Open the circuit.
	for range 3 {
		s.RecordOutcome("ddg", engine.StatusBlocked, 0)
	}
	now = now.Add(30 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("expected half-open probe allowed")
	}
	if ok, _ := s.Allow("ddg"); ok {
		t.Fatal("expected concurrent half-open probe denied while in-flight")
	}

	// Releasing probe (e.g. local Acquire timeout) must clear probeInFlight without recording failure.
	s.ReleaseProbe("ddg")
	if c := s.Circuit("ddg"); c.State != "half_open" {
		t.Fatalf("expected state to remain half_open after ReleaseProbe, got %+v", c)
	}
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("expected probe allowed again immediately after ReleaseProbe")
	}

	// Leaked probe expires after probeSafetyExpiry (60s) so engine cannot permanently wedge.
	now = now.Add(60 * time.Second)
	if ok, _ := s.Allow("ddg"); !ok {
		t.Fatal("expected leaked half-open probe to expire after 60s")
	}
}

func TestStackExchangeOKBackoffAnd30mLadderConsistency(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2,
		WithNow(func() time.Time { return now }),
		WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	// HTTP 200 with backoff=12s must enforce retryUntil while keeping circuit closed.
	s.RecordOutcome("stackexchange", engine.StatusOK, 12*time.Second)
	if c := s.Circuit("stackexchange"); c.State != "closed" || c.CooldownRemaining != 12*time.Second {
		t.Fatalf("Circuit after OK+backoff = %+v, want closed with 12s CooldownRemaining", c)
	}
	if ok, retry := s.Allow("stackexchange"); ok || retry != 12*time.Second {
		t.Fatalf("Allow after OK+backoff = (%v, %v), want (false, 12s)", ok, retry)
	}
	now = now.Add(12 * time.Second)
	if ok, _ := s.Allow("stackexchange"); !ok {
		t.Fatal("expected Allow after backoff elapsed")
	}
	s.RecordOutcome("stackexchange", engine.StatusOK, 0)
	if c := s.Circuit("stackexchange"); c.CooldownRemaining != 0 {
		t.Fatalf("expected CooldownRemaining cleared on OK without backoff, got %+v", c)
	}

	// Backoff ladder climbs all the way to 30m (1800s).
	for range 3 {
		s.RecordOutcome("ddg", engine.StatusBlocked, 0)
	}
	wantDurations := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		120 * time.Second,
		300 * time.Second,
		600 * time.Second,
		1200 * time.Second,
		1800 * time.Second,
		1800 * time.Second,
	}
	for i, want := range wantDurations {
		c := s.Circuit("ddg")
		if c.State != "open" || c.CooldownRemaining != want {
			t.Fatalf("step %d: circuit = %+v, want open %v", i, c, want)
		}
		now = now.Add(want)
		if ok, _ := s.Allow("ddg"); !ok {
			t.Fatalf("step %d: expected probe allowed after %v", i, want)
		}
		if i < len(wantDurations)-1 {
			s.RecordOutcome("ddg", engine.StatusError, 0)
		}
	}

	// RetryAfter > maxBackoff clamps to 30m and Circuit() matches Allow().
	s.RecordOutcome("se2", engine.StatusRateLimited, 2*time.Hour)
	c2 := s.Circuit("se2")
	if c2.CooldownRemaining != 30*time.Minute {
		t.Fatalf("clamped CooldownRemaining = %v, want 30m", c2.CooldownRemaining)
	}
	if ok, retry := s.Allow("se2"); ok || retry != 30*time.Minute {
		t.Fatalf("Allow clamped = (%v, %v), want (false, 30m)", ok, retry)
	}
}

func TestDoSingleflightPanicRecovery(t *testing.T) {
	s := New(4, 4, 2)
	_, err := s.DoSingleflight(context.Background(), "panic-key", func(context.Context) (any, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "singleflight panic") {
		t.Fatalf("expected panic converted to error, got %v", err)
	}
	// Flight entry must have been removed so subsequent calls with the same key run normally.
	val, err := s.DoSingleflight(context.Background(), "panic-key", func(context.Context) (any, error) {
		return "recovered", nil
	})
	if err != nil || val != "recovered" {
		t.Fatalf("subsequent DoSingleflight = (%v, %v), want (recovered, nil)", val, err)
	}
}

func TestDecreasingRetryAfterDoesNotShortenOpenUntil(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(10, 10, 2,
		WithNow(func() time.Time { return now }),
		WithJitter(func(base time.Duration) time.Duration { return base }),
	)

	s.RecordOutcome("ddg", engine.StatusRateLimited, 120*time.Second)
	s.RecordOutcome("ddg", engine.StatusRateLimited, 5*time.Second)

	now = now.Add(10 * time.Second)
	ci := s.Circuit("ddg")
	if ci.State != "open" || ci.CooldownRemaining != 110*time.Second {
		t.Fatalf("Circuit after decreasing Retry-After = %+v, want open 110s", ci)
	}
	if ok, retry := s.Allow("ddg"); ok || retry != 110*time.Second {
		t.Fatalf("Allow after decreasing Retry-After = (%v, %v), want (false, 110s)", ok, retry)
	}

	// Even when 60s backoff ladder triggers, openUntil must stay >= retryUntil (120s from t0 -> 110s remaining).
	s.RecordOutcome("ddg", engine.StatusError, 2*time.Second)
	ci = s.Circuit("ddg")
	if ci.State != "open" || ci.CooldownRemaining != 110*time.Second {
		t.Fatalf("Circuit after subsequent error = %+v, want open 110s", ci)
	}
}
