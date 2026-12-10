package pipeline

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	defaultSpillRetention = 24 * time.Hour
	defaultSpillMaxBytes  = 256 * 1024 * 1024
)

func spillBatchToFiles(res *engine.BatchResult, spillRoot string, retention time.Duration, maxBytes int64, now time.Time) error {
	if strings.TrimSpace(spillRoot) == "" {
		return serr.New(serr.CodeInternal, "spill directory is not configured")
	}
	if retention <= 0 {
		retention = defaultSpillRetention
	}
	if maxBytes <= 0 {
		maxBytes = defaultSpillMaxBytes
	}

	if err := ensureSafeSpillRoot(spillRoot); err != nil {
		return err
	}

	pruneExpiredSpillDirs(spillRoot, now.Add(-retention))

	batchDirName := fmt.Sprintf("batch-%s-%s", now.UTC().Format("20060102T150405Z"), randomHex(4))
	batchDir := filepath.Join(spillRoot, batchDirName)
	if err := os.MkdirAll(batchDir, 0o700); err != nil {
		return serr.Wrap(serr.CodeInternal, "create batch spill directory", err)
	}

	for i := range res.Items {
		item := &res.Items[i]
		fileName := fmt.Sprintf("%03d-%s.json", i+1, slugify(item.Query))
		fullPath := filepath.Join(batchDir, fileName)

		payload, err := json.MarshalIndent(item, "", "  ")
		if err != nil {
			return serr.Wrap(serr.CodeInternal, "marshal batch spill item", err)
		}
		if err := writeFileAtomic(fullPath, payload, 0o600); err != nil {
			return serr.Wrap(serr.CodeInternal, "write batch spill file", err)
		}

		item.FullOutputPath = fullPath
		item.Results = compactTopResults(item.Results, 3, 120)
	}

	enforceSpillMaxBytes(spillRoot, maxBytes, batchDirName)
	res.SpilledToFiles = true
	return nil
}

// ReapSpillDir prunes expired batch spill directories and enforces maxBytes on spillRoot
// if spillRoot exists as a safe non-symlink directory (M4).
func ReapSpillDir(spillRoot string, maxAge time.Duration, maxBytes int64) {
	if strings.TrimSpace(spillRoot) == "" {
		return
	}
	info, err := os.Lstat(spillRoot) //nolint:gosec // Caller-configured spill root validated as real directory below.
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if err := checkSpillAncestors(spillRoot); err != nil {
		return
	}
	if maxAge <= 0 {
		maxAge = defaultSpillRetention
	}
	if maxBytes <= 0 {
		maxBytes = defaultSpillMaxBytes
	}
	pruneExpiredSpillDirs(spillRoot, time.Now().Add(-maxAge))
	enforceSpillMaxBytes(spillRoot, maxBytes, "")
}

func ensureSafeSpillRoot(spillRoot string) error {
	if err := checkSpillAncestors(spillRoot); err != nil {
		return err
	}
	info, err := os.Lstat(spillRoot)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(spillRoot, 0o700); err != nil {
				return serr.Wrap(serr.CodeInternal, "create spill root", err)
			}
			info, err = os.Lstat(spillRoot)
			if err != nil {
				return serr.Wrap(serr.CodeInternal, "stat spill root", err)
			}
		} else {
			return serr.Wrap(serr.CodeInternal, "stat spill root", err)
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return serr.New(serr.CodeInvalidRequest, "refusing symlinked spill directory: "+spillRoot)
	}
	if !info.IsDir() {
		return serr.New(serr.CodeInvalidRequest, "spill path is not a directory: "+spillRoot)
	}
	if info.Mode().Perm() != 0o700 {
		_ = os.Chmod(spillRoot, 0o700) //nolint:gosec // spillRoot is validated as a directory requiring 0700 owner-only access.
	}
	return nil
}

func checkSpillAncestors(spillRoot string) error {
	cleanRoot := filepath.Clean(spillRoot)
	cleanTmp := filepath.Clean(os.TempDir())

	for cur := cleanRoot; cur != ""; {
		if cleanTmp != "" && cur == cleanTmp {
			break
		}
		if runtime.GOOS == "darwin" && (cur == "/var" || cur == "/tmp" || cur == "/etc") {
			break
		}
		info, err := os.Lstat(cur) //nolint:gosec // Walking ancestors to refuse symlink traversal before MkdirAll.
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return serr.New(serr.CodeInvalidRequest, "refusing symlinked spill directory: "+cur)
			}
			if !info.IsDir() {
				return serr.New(serr.CodeInvalidRequest, "spill path is not a directory: "+cur)
			}
		} else if !os.IsNotExist(err) {
			return serr.Wrap(serr.CodeInternal, "stat spill ancestor", err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return nil
}

func pruneExpiredSpillDirs(spillRoot string, cutoff time.Time) {
	entries, err := os.ReadDir(spillRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "batch-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			removeSpillSubdir(filepath.Join(spillRoot, entry.Name()))
		}
	}
}

func enforceSpillMaxBytes(spillRoot string, maxBytes int64, keepDirName string) {
	entries, err := os.ReadDir(spillRoot)
	if err != nil {
		return
	}
	type dirStat struct {
		name    string
		path    string
		modTime time.Time
		bytes   int64
	}
	var dirs []dirStat
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "batch-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(spillRoot, entry.Name())
		sz := dirSize(p)
		total += sz
		dirs = append(dirs, dirStat{
			name:    entry.Name(),
			path:    p,
			modTime: info.ModTime(),
			bytes:   sz,
		})
	}
	if total <= maxBytes {
		return
	}
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].modTime.Before(dirs[j].modTime)
	})
	for _, d := range dirs {
		if total <= maxBytes {
			break
		}
		if d.name == keepDirName {
			continue
		}
		removeSpillSubdir(d.path)
		total -= d.bytes
	}
}

func dirSize(dir string) int64 {
	var total int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total
}

func removeSpillSubdir(dir string) {
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	_ = os.Remove(dir)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".spill-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func compactTopResults(results []engine.ResultItem, maxItems, maxSnippetChars int) []engine.ResultItem {
	if len(results) == 0 {
		return nil
	}
	n := len(results)
	if n > maxItems {
		n = maxItems
	}
	out := make([]engine.ResultItem, n)
	for i := 0; i < n; i++ {
		item := results[i]
		item.Structured = nil
		item.Snippet = trimRunes(item.Snippet, maxSnippetChars)
		out[i] = item
	}
	return out
}

func trimBatchToBudget(res *engine.BatchResult, maxTotalChars int) {
	if maxTotalChars <= 0 {
		return
	}
	if serializedLen(res) <= maxTotalChars {
		return
	}

	// Pass 1: copy each item's Results slice before mutating snippets/structured payloads (P1-2/P1-4).
	for i := range res.Items {
		if len(res.Items[i].Results) == 0 {
			continue
		}
		cp := make([]engine.ResultItem, len(res.Items[i].Results))
		for j, r := range res.Items[i].Results {
			r.Structured = nil
			r.Snippet = trimRunes(r.Snippet, 120)
			cp[j] = r
		}
		res.Items[i].Results = cp
	}
	if serializedLen(res) <= maxTotalChars {
		return
	}

	// Pass 2: pop trailing results round-robin until within budget.
	for {
		progressed := false
		for i := len(res.Items) - 1; i >= 0; i-- {
			if len(res.Items[i].Results) > 0 {
				res.Items[i].Results = res.Items[i].Results[:len(res.Items[i].Results)-1]
				progressed = true
				if serializedLen(res) <= maxTotalChars {
					return
				}
			}
		}
		if !progressed {
			return
		}
	}
}

func serializedLen(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

func trimRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return string(runes[:maxChars-3]) + "..."
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case unicode.IsSpace(r) || r == '-' || r == '_' || r == '/' || r == ':':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
		if b.Len() >= 36 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "query"
	}
	return out
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(buf)
}
