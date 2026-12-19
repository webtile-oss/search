package scheduler

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Block state persistence.
//
// An upstream that answers with a bot challenge (StatusBlocked, for example DuckDuckGo's
// HTTP 202 anomaly page) stays blocked for hours, not minutes. Every MCP session, CLI run
// and daemon restart builds a fresh Scheduler, so an in-memory ladder alone restarts at
// its first rung each time and keeps paying for requests that cannot succeed. The
// scheduler therefore records each engine's blocked level and cooldown deadline in a
// small JSON file and seeds new schedulers from it. The file is best effort: read and
// write errors are ignored and never fail a search.

const (
	blockStateVersion  = 1
	maxBlockStateBytes = 64 << 10
)

type blockRecord struct {
	Level int       `json:"level"`
	Until time.Time `json:"until"`
}

type blockFile struct {
	Version int                    `json:"version"`
	Engines map[string]blockRecord `json:"engines"`
}

// WithBlockStatePath persists blocked-engine cooldowns at path so new processes honor them.
// An empty path disables persistence.
func WithBlockStatePath(path string) Option {
	return func(s *Scheduler) {
		s.blockStatePath = path
	}
}

func readBlockFile(path string) blockFile {
	out := blockFile{Version: blockStateVersion, Engines: map[string]blockRecord{}}
	f, err := os.Open(path) //nolint:gosec // Path is the scheduler's own cache file.
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBlockStateBytes+1))
	if err != nil || len(data) > maxBlockStateBytes {
		return out
	}
	var parsed blockFile
	if json.Unmarshal(data, &parsed) != nil || parsed.Version != blockStateVersion {
		return out
	}
	for id, rec := range parsed.Engines {
		if id != "" {
			out.Engines[id] = rec
		}
	}
	return out
}

// loadBlockStateLocked seeds engine states from the persisted file. Caller holds s.mu
// (or owns s exclusively during construction).
func (s *Scheduler) loadBlockStateLocked() {
	if s.blockStatePath == "" {
		return
	}
	now := s.now()
	for id, rec := range readBlockFile(s.blockStatePath).Engines {
		level := min(max(rec.Level, 0), len(blockedBackoffLadder)-1)
		// Clamp corrupt or clock-skewed deadlines to the longest rung.
		until := rec.Until
		if latest := now.Add(maxBlockedBackoff); until.After(latest) {
			until = latest
		}
		es := s.engineLocked(id)
		es.blockedLevel = level
		if until.After(now) {
			es.state = circuitStateOpen
			es.openUntil = until
		}
	}
}

// saveBlockStateLocked merges engineID's blocked state into the persisted file. A zero
// blocked level with no pending cooldown removes the entry. Caller holds s.mu.
func (s *Scheduler) saveBlockStateLocked(engineID string, es *engineState) {
	if s.blockStatePath == "" {
		return
	}
	bf := readBlockFile(s.blockStatePath)
	now := s.now()
	if es.blockedLevel == 0 && !es.openUntil.After(now) {
		if _, ok := bf.Engines[engineID]; !ok {
			return
		}
		delete(bf.Engines, engineID)
	} else {
		bf.Engines[engineID] = blockRecord{Level: es.blockedLevel, Until: es.openUntil.UTC()}
	}
	_ = writeBlockFile(s.blockStatePath, bf)
}

func writeBlockFile(path string, bf blockFile) error {
	data, err := json.MarshalIndent(bf, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".engine-blocks-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(append(data, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
