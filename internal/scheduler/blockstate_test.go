package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

func TestBlockStatePersistsAcrossSchedulers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine-blocks.json")
	now := time.Unix(1_700_000_000, 0)
	newSched := func() *Scheduler {
		return New(10, 10, 2,
			WithNow(func() time.Time { return now }),
			WithJitter(func(base time.Duration) time.Duration { return base }),
			WithBlockStatePath(path),
		)
	}

	s1 := newSched()
	s1.RecordOutcome("ddg", engine.StatusBlocked, 0)
	if c := s1.Circuit("ddg"); c.State != "open" || c.CooldownRemaining != 3*time.Minute {
		t.Fatalf("first block = %+v, want open 3m", c)
	}

	// A new process (fresh scheduler) must still see the open circuit.
	now = now.Add(time.Minute)
	s2 := newSched()
	if c := s2.Circuit("ddg"); c.State != "open" || c.CooldownRemaining != 2*time.Minute {
		t.Fatalf("restored circuit = %+v, want open 2m", c)
	}
	if ok, _ := s2.Allow("ddg"); ok {
		t.Fatal("restored open circuit must not allow requests")
	}

	// After the cooldown, a failed probe in yet another process escalates instead of restarting at 3m.
	now = now.Add(2 * time.Minute)
	s3 := newSched()
	if ok, _ := s3.Allow("ddg"); !ok {
		t.Fatal("expected half-open probe after restored cooldown expired")
	}
	s3.RecordOutcome("ddg", engine.StatusBlocked, 0)
	if c := s3.Circuit("ddg"); c.CooldownRemaining != 30*time.Minute {
		t.Fatalf("escalated cooldown = %+v, want 30m", c)
	}

	// A healthy response clears the persisted entry.
	now = now.Add(30 * time.Minute)
	s4 := newSched()
	if ok, _ := s4.Allow("ddg"); !ok {
		t.Fatal("expected probe after 30m")
	}
	s4.RecordOutcome("ddg", engine.StatusOK, 0)
	if got := readBlockFile(path).Engines; len(got) != 0 {
		t.Fatalf("persisted engines after OK = %+v, want none", got)
	}
	s5 := newSched()
	s5.RecordOutcome("ddg", engine.StatusBlocked, 0)
	if c := s5.Circuit("ddg"); c.CooldownRemaining != 3*time.Minute {
		t.Fatalf("block after reset = %+v, want 3m", c)
	}
}

func TestBlockStateIgnoresCorruptAndClampsFutureDeadlines(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_700_000_000, 0)

	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(10, 10, 2, WithNow(func() time.Time { return now }), WithBlockStatePath(corrupt))
	if c := s.Circuit("ddg"); c.State != "closed" {
		t.Fatalf("corrupt file must be ignored, got %+v", c)
	}

	skewed := filepath.Join(dir, "skewed.json")
	if err := writeBlockFile(skewed, blockFile{
		Version: blockStateVersion,
		Engines: map[string]blockRecord{"ddg": {Level: 99, Until: now.Add(48 * time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}
	s = New(10, 10, 2, WithNow(func() time.Time { return now }), WithBlockStatePath(skewed))
	if c := s.Circuit("ddg"); c.CooldownRemaining != maxBlockedBackoff {
		t.Fatalf("skewed deadline = %+v, want clamp to %v", c, maxBlockedBackoff)
	}
}

func TestBlockStateDisabledWithoutPath(t *testing.T) {
	s := New(10, 10, 2)
	s.RecordOutcome("ddg", engine.StatusBlocked, 0)
	if s.blockStatePath != "" {
		t.Fatal("expected no persistence path by default")
	}
}
