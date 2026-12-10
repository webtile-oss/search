package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestLRUDisabled(t *testing.T) {
	c := New(0)
	c.Set("k", "v", time.Minute, 10)
	if val, _, ok := c.Get("k"); ok || val != nil {
		t.Fatalf("disabled cache returned (%v, %v)", val, ok)
	}
	st := c.Stats()
	if st.Enabled || st.MaxBytes != 0 || st.Entries != 0 {
		t.Fatalf("unexpected disabled stats: %+v", st)
	}
}

func TestLRUTTLAndEvictionOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newWithClock(100, func() time.Time { return now })

	c.Set("a", "va", 10*time.Second, 40)
	c.Set("b", "vb", 10*time.Second, 40)

	now = now.Add(3 * time.Second)
	// Touch "a" so "b" becomes least recently used.
	if val, age, ok := c.Get("a"); !ok || val != "va" || age != 3*time.Second {
		t.Fatalf("Get(a) = (%v, %v, %v), want (va, 3s, true)", val, age, ok)
	}

	// Inserting "c" (40 bytes) brings total to 120 > 100, evicting "b".
	c.Set("c", "vc", 10*time.Second, 40)
	if _, _, ok := c.Get("b"); ok {
		t.Fatal("expected b to be evicted")
	}
	if _, _, ok := c.Get("a"); !ok {
		t.Fatal("expected a to remain cached")
	}
	if _, _, ok := c.Get("c"); !ok {
		t.Fatal("expected c to remain cached")
	}

	// Updating existing key adjusts UsedBytes cleanly.
	c.Set("c", "vc2", 10*time.Second, 50)
	st := c.Stats()
	if st.UsedBytes != 90 || st.Evictions != 1 || st.Entries != 2 {
		t.Fatalf("unexpected stats after update: %+v", st)
	}

	// Oversized entry (> maxBytes) is ignored.
	c.Set("huge", "x", 10*time.Second, 200)
	if _, _, ok := c.Get("huge"); ok {
		t.Fatal("oversized item should not be cached")
	}

	// TTL expiry removes entry on Get.
	now = now.Add(11 * time.Second)
	if _, _, ok := c.Get("a"); ok {
		t.Fatal("expected a to expire after TTL")
	}
}

func TestLRUConcurrentRace(t *testing.T) {
	c := New(1024)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 200 {
				key := fmt.Sprintf("k-%d-%d", id, i%25)
				c.Set(key, i, time.Minute, 64)
				c.Get(key)
				_ = c.Stats()
			}
		}(g)
	}
	wg.Wait()
	st := c.Stats()
	if st.UsedBytes > st.MaxBytes {
		t.Fatalf("UsedBytes %d exceeded MaxBytes %d", st.UsedBytes, st.MaxBytes)
	}
}
