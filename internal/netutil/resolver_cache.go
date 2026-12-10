package netutil

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

const maxCacheTTL = 30 * time.Second

type cacheEntry struct {
	addrs   []netip.Addr
	expires time.Time
}

type lookupCall struct {
	done   chan struct{}
	refs   int
	cancel context.CancelFunc
	addrs  []netip.Addr
	err    error
}

type cachedResolver struct {
	inner      Resolver
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]cacheEntry
	order   []string
	calls   map[string]*lookupCall
}

// NewCachedResolver wraps inner with a bounded FIFO DNS cache of at most maxEntries hosts.
//
// Entries live for min(maxTTL, 30s). Errors and empty results are never cached.
// Concurrent misses for the same host share one inner lookup, canceled only when every
// waiting caller cancels. When maxEntries <= 0, inner is returned unchanged.
func NewCachedResolver(inner Resolver, maxEntries int, maxTTL time.Duration) Resolver {
	if maxEntries <= 0 {
		return inner
	}
	return newCachedResolver(inner, maxEntries, maxTTL, time.Now)
}

func newCachedResolver(inner Resolver, maxEntries int, maxTTL time.Duration, now func() time.Time) *cachedResolver {
	ttl := maxTTL
	if ttl <= 0 || ttl > maxCacheTTL {
		ttl = maxCacheTTL
	}
	return &cachedResolver{
		inner:      inner,
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		entries:    make(map[string]cacheEntry),
		calls:      make(map[string]*lookupCall),
	}
}

// LookupNetIP returns a cached result for network and host, or joins/starts an inner lookup.
func (c *cachedResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	key := network + "|" + strings.ToLower(host)

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && c.now().Before(entry.expires) {
		c.mu.Unlock()
		return slices.Clone(entry.addrs), nil
	}
	call, ok := c.calls[key]
	if ok {
		call.refs++
	} else {
		call = c.startLocked(ctx, network, host, key)
	}
	c.mu.Unlock()

	return c.await(ctx, host, key, call)
}

func (c *cachedResolver) startLocked(ctx context.Context, network, host, key string) *lookupCall {
	lookupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &lookupCall{done: make(chan struct{}), refs: 1, cancel: cancel}
	c.calls[key] = call
	go c.run(lookupCtx, network, host, key, call)
	return call
}

func (c *cachedResolver) run(ctx context.Context, network, host, key string, call *lookupCall) {
	addrs, err := c.inner.LookupNetIP(ctx, network, host)

	c.mu.Lock()
	if c.calls[key] == call {
		delete(c.calls, key)
	}
	if err == nil && len(addrs) > 0 {
		c.storeLocked(key, addrs)
	}
	call.addrs, call.err = addrs, err
	c.mu.Unlock()

	call.cancel()
	close(call.done)
}

func (c *cachedResolver) await(ctx context.Context, host, key string, call *lookupCall) ([]netip.Addr, error) {
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return slices.Clone(call.addrs), nil
	case <-ctx.Done():
		c.release(key, call)
		return nil, fmt.Errorf("dns lookup for %s: %w", host, ctx.Err())
	}
}

func (c *cachedResolver) release(key string, call *lookupCall) {
	c.mu.Lock()
	defer c.mu.Unlock()

	call.refs--
	if call.refs > 0 {
		return
	}
	if c.calls[key] == call {
		delete(c.calls, key)
	}
	call.cancel()
}

func (c *cachedResolver) storeLocked(key string, addrs []netip.Addr) {
	entry := cacheEntry{addrs: slices.Clone(addrs), expires: c.now().Add(c.ttl)}
	if _, exists := c.entries[key]; exists {
		c.entries[key] = entry
		return
	}
	for len(c.entries) >= c.maxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	c.entries[key] = entry
	c.order = append(c.order, key)
}
