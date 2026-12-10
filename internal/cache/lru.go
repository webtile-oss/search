// Package cache provides a byte-bounded, ephemeral RAM-only LRU TTL cache
// implementing engine.ResultCache with zero disk writes.
package cache

import (
	"container/list"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

type entry struct {
	key       string
	val       any
	costBytes int64
	createdAt time.Time
	expiresAt time.Time
}

// LRU is a thread-safe, byte-bounded, ephemeral in-memory TTL LRU cache.
type LRU struct {
	maxBytes int64
	now      func() time.Time

	mu        sync.Mutex
	items     map[string]*list.Element
	order     *list.List
	usedBytes int64
	hits      int64
	misses    int64
	evictions int64
}

var _ engine.ResultCache = (*LRU)(nil)

// New returns an ephemeral RAM-only LRU cache bounded by maxBytes.
// When maxBytes <= 0, caching is disabled and Get/Set become no-ops.
func New(maxBytes int64) *LRU {
	return newWithClock(maxBytes, time.Now)
}

func newWithClock(maxBytes int64, now func() time.Time) *LRU {
	if now == nil {
		now = time.Now
	}
	if maxBytes <= 0 {
		return &LRU{maxBytes: 0, now: now}
	}
	return &LRU{
		maxBytes: maxBytes,
		now:      now,
		items:    make(map[string]*list.Element),
		order:    list.New(),
	}
}

// Get returns the cached value and its age if present and unexpired.
func (c *LRU) Get(key string) (any, time.Duration, bool) {
	if c.maxBytes <= 0 {
		return nil, 0, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, 0, false
	}
	item := elem.Value.(*entry)
	now := c.now()
	if !now.Before(item.expiresAt) {
		c.removeElement(elem, false)
		c.misses++
		return nil, 0, false
	}
	c.order.MoveToFront(elem)
	c.hits++
	age := max(now.Sub(item.createdAt), 0)
	return cloneCachedValue(item.val), age, true
}

// Set stores val under key for ttl charging costBytes against maxBytes,
// evicting oldest entries as needed. Entries with ttl <= 0 or costBytes > maxBytes are not stored.
func (c *LRU) Set(key string, val any, ttl time.Duration, costBytes int64) {
	if c.maxBytes <= 0 {
		return
	}
	if costBytes <= 0 {
		costBytes = int64(len(key)) + 64
	}
	cloned := cloneCachedValue(val)

	c.mu.Lock()
	defer c.mu.Unlock()

	if ttl <= 0 || costBytes > c.maxBytes {
		if elem, ok := c.items[key]; ok {
			c.removeElement(elem, false)
		}
		return
	}

	now := c.now()
	if elem, ok := c.items[key]; ok {
		item := elem.Value.(*entry)
		c.usedBytes += costBytes - item.costBytes
		item.val = cloned
		item.costBytes = costBytes
		item.createdAt = now
		item.expiresAt = now.Add(ttl)
		c.order.MoveToFront(elem)
	} else {
		item := &entry{
			key:       key,
			val:       cloned,
			costBytes: costBytes,
			createdAt: now,
			expiresAt: now.Add(ttl),
		}
		elem := c.order.PushFront(item)
		c.items[key] = elem
		c.usedBytes += costBytes
	}

	for c.usedBytes > c.maxBytes && c.order.Len() > 0 {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeElement(back, true)
	}
}

// Stats returns a point-in-time snapshot of cache usage and hit/miss/eviction counters.
func (c *LRU) Stats() engine.CacheStats {
	if c.maxBytes <= 0 {
		return engine.CacheStats{Enabled: false}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	return engine.CacheStats{
		Enabled:   true,
		Entries:   len(c.items),
		UsedBytes: c.usedBytes,
		MaxBytes:  c.maxBytes,
		Hits:      c.hits,
		Misses:    c.misses,
		Evictions: c.evictions,
	}
}

func (c *LRU) removeElement(elem *list.Element, countEviction bool) {
	item := elem.Value.(*entry)
	c.order.Remove(elem)
	delete(c.items, item.key)
	c.usedBytes -= item.costBytes
	if countEviction {
		c.evictions++
	}
}

func cloneCachedValue(val any) any {
	switch v := val.(type) {
	case engine.SearchResult:
		return cloneSearchResult(v)
	case *engine.SearchResult:
		if v == nil {
			return (*engine.SearchResult)(nil)
		}
		cp := cloneSearchResult(*v)
		return &cp
	case engine.LookupResult:
		return cloneLookupResult(v)
	case *engine.LookupResult:
		if v == nil {
			return (*engine.LookupResult)(nil)
		}
		cp := cloneLookupResult(*v)
		return &cp
	default:
		return val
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
