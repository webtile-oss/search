package feeds

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	defaultPerFeedTimeout = 2500 * time.Millisecond
	defaultMaxConcurrency = 4
	cacheSchemaVersion    = 1
)

// StoreOption customizes Store behavior (primarily for testing).
type StoreOption func(*Store)

// WithRefreshTTL overrides the lazy feed cache TTL.
func WithRefreshTTL(d time.Duration) StoreOption {
	return func(s *Store) {
		if d > 0 {
			s.ttl = d
		}
	}
}

// WithPerFeedTimeout overrides the per-feed HTTP fetch timeout cap.
func WithPerFeedTimeout(d time.Duration) StoreOption {
	return func(s *Store) {
		if d > 0 {
			s.perFeedTimeout = d
		}
	}
}

// WithClock overrides the clock used for TTL and cache timestamps.
func WithClock(fn func() time.Time) StoreOption {
	return func(s *Store) {
		if fn != nil {
			s.now = fn
		}
	}
}

// RefreshStats summarizes what happened during a lazy RefreshAndCollect pass.
type RefreshStats struct {
	TotalFeeds   int
	FreshFeeds   int
	FetchedFeeds int
	NotModified  int
	FailedFeeds  int
	StaleUsed    int
	FirstStatus  engine.Status
	FirstReason  string
}

// Store manages lazy conditional-HTTP feed fetching, bounded RAM caching,
// and optional 0600 disk cache persistence without any background goroutines.
type Store struct {
	doer           engine.HTTPDoer
	userAgent      string
	cachePath      string
	ttl            time.Duration
	perFeedTimeout time.Duration
	maxConcurrency int
	now            func() time.Time

	refreshSem chan struct{}

	mu         sync.RWMutex
	diskLoaded bool
	entries    map[string]CachedFeed
	gen        uint64
	idxGen     uint64
	idxKey     string
	idx        *Index
}

// NewStore creates a Store. It performs zero network and zero disk I/O at construction time.
func NewStore(doer engine.HTTPDoer, userAgent, cachePath string, opts ...StoreOption) *Store {
	s := &Store{
		doer:           doer,
		userAgent:      strings.TrimSpace(userAgent),
		cachePath:      strings.TrimSpace(cachePath),
		ttl:            DefaultRefreshTTL,
		perFeedTimeout: defaultPerFeedTimeout,
		maxConcurrency: defaultMaxConcurrency,
		now:            time.Now,
		refreshSem:     make(chan struct{}, 1),
		entries:        make(map[string]CachedFeed),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Search refreshes any stale feeds, reuses or builds the cached in-memory BM25 inverted index
// for the current feed snapshot, and returns ranked items alongside total indexed item count.
func (s *Store) Search(ctx context.Context, sources []FeedSource, query string, opts SearchOptions) ([]ScoredItem, int, RefreshStats) {
	stats := s.refreshIfNeeded(ctx, sources)
	if len(sources) == 0 {
		return nil, 0, stats
	}
	idx := s.indexForSources(sources)
	if idx == nil || idx.Len() == 0 {
		return nil, 0, stats
	}
	return idx.Rank(query, opts), idx.Len(), stats
}

// RefreshAndCollect lazily loads the optional disk cache on first call, refreshes any stale feeds
// concurrently with conditional ETag/If-Modified-Since headers, and returns deduplicated items.
func (s *Store) RefreshAndCollect(ctx context.Context, sources []FeedSource) ([]Item, RefreshStats) {
	stats := s.refreshIfNeeded(ctx, sources)
	if len(sources) == 0 {
		return nil, stats
	}
	items := s.collectItems(sources)
	return items, stats
}

func (s *Store) refreshIfNeeded(ctx context.Context, sources []FeedSource) RefreshStats {
	stats := RefreshStats{TotalFeeds: len(sources)}
	if len(sources) == 0 {
		return stats
	}

	s.ensureDiskLoaded()

	now := s.now().UTC()
	stale := s.findStaleSources(sources, now)
	stats.FreshFeeds = len(sources) - len(stale)

	if len(stale) > 0 && s.doer != nil {
		acquired := false
		select {
		case s.refreshSem <- struct{}{}:
			acquired = true
		case <-ctx.Done():
			stats.FailedFeeds = len(stale)
			stats.FirstStatus = engine.StatusTimeout
			stats.FirstReason = serr.SanitizeErrorMessage(ctx.Err().Error())
		}
		if acquired {
			defer func() { <-s.refreshSem }()
			now = s.now().UTC()
			stale = s.findStaleSources(sources, now)
			stats.FreshFeeds = len(sources) - len(stale)
			if len(stale) > 0 {
				s.refreshBatch(ctx, stale, now, &stats)
			}
		}
	} else if len(stale) > 0 && s.doer == nil {
		stats.FailedFeeds = len(stale)
		stats.FirstStatus = engine.StatusError
		stats.FirstReason = "http doer is nil"
	}
	return stats
}

func sourcesIndexKey(sources []FeedSource) string {
	var b strings.Builder
	for _, src := range sources {
		b.WriteString(src.URL)
		b.WriteByte('|')
		b.WriteString(src.Name)
		b.WriteByte('|')
		b.WriteString(src.Vertical)
		b.WriteByte('|')
		b.WriteString(src.License)
		for _, t := range src.Tags {
			b.WriteByte(',')
			b.WriteString(t)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (s *Store) indexForSources(sources []FeedSource) *Index {
	key := sourcesIndexKey(sources)
	s.mu.RLock()
	if s.idx != nil && s.idxGen == s.gen && s.idxKey == key {
		idx := s.idx
		s.mu.RUnlock()
		return idx
	}
	s.mu.RUnlock()

	items := s.collectItems(sources)
	built := BuildIndex(items)

	s.mu.Lock()
	// Cache the built index if the store generation did not advance during collection.
	s.idx = built
	s.idxGen = s.gen
	s.idxKey = key
	s.mu.Unlock()
	return built
}

func (s *Store) findStaleSources(sources []FeedSource, now time.Time) []FeedSource {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var stale []FeedSource
	for _, src := range sources {
		entry, ok := s.entries[src.URL]
		if !ok || entry.FetchedAt.IsZero() || now.Sub(entry.FetchedAt) >= s.ttl {
			stale = append(stale, src)
		}
	}
	return stale
}

type fetchOutcome struct {
	src        FeedSource
	updated    bool
	notMod     bool
	entry      CachedFeed
	failStatus engine.Status
	failReason string
}

func (s *Store) refreshBatch(ctx context.Context, stale []FeedSource, now time.Time, stats *RefreshStats) {
	workers := min(s.maxConcurrency, len(stale))
	if workers < 1 {
		workers = 1
	}

	jobs := make(chan FeedSource, len(stale))
	for _, src := range stale {
		jobs <- src
	}
	close(jobs)

	outcomes := make([]fetchOutcome, 0, len(stale))
	var outMu sync.Mutex

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for src := range jobs {
				res := s.fetchOne(ctx, src, now)
				outMu.Lock()
				outcomes = append(outcomes, res)
				outMu.Unlock()
			}
		}()
	}
	wg.Wait()

	changed := false
	s.mu.Lock()
	for _, res := range outcomes {
		switch {
		case res.notMod:
			stats.NotModified++
			existing := s.entries[res.src.URL]
			existing.FetchedAt = res.entry.FetchedAt
			if res.entry.ETag != "" {
				existing.ETag = res.entry.ETag
			}
			if res.entry.LastModified != "" {
				existing.LastModified = res.entry.LastModified
			}
			s.entries[res.src.URL] = existing
			changed = true
		case res.updated:
			stats.FetchedFeeds++
			s.entries[res.src.URL] = res.entry
			changed = true
		default:
			stats.FailedFeeds++
			if stats.FirstStatus == "" {
				stats.FirstStatus = res.failStatus
				stats.FirstReason = res.failReason
			}
			if existing, ok := s.entries[res.src.URL]; ok && len(existing.Items) > 0 {
				stats.StaleUsed++
			}
		}
	}
	s.evictOverflowLocked()
	if changed {
		s.gen++
		s.idx = nil
	}
	var snapshot []CachedFeed
	if changed && s.cachePath != "" {
		snapshot = s.snapshotLocked()
	}
	s.mu.Unlock()

	if len(snapshot) > 0 {
		_ = saveDiskCache(s.cachePath, snapshot)
	}
}

func (s *Store) fetchOne(ctx context.Context, src FeedSource, now time.Time) fetchOutcome {
	u, err := url.Parse(src.URL)
	if err != nil || u.Hostname() == "" {
		return fetchOutcome{src: src, failStatus: engine.StatusError, failReason: "invalid feed URL"}
	}
	feedHost := strings.ToLower(u.Hostname())

	s.mu.RLock()
	prev, hasPrev := s.entries[src.URL]
	s.mu.RUnlock()

	headers := make(http.Header)
	if s.userAgent != "" {
		headers.Set("User-Agent", s.userAgent)
	}
	headers.Set("Accept", "application/rss+xml, application/atom+xml, application/xml;q=0.9, text/xml;q=0.8")
	if hasPrev {
		if prev.ETag != "" {
			headers.Set("If-None-Match", prev.ETag)
		}
		if prev.LastModified != "" {
			headers.Set("If-Modified-Since", prev.LastModified)
		}
	}

	feedCtx, cancel := context.WithTimeout(ctx, s.perFeedTimeout)
	defer cancel()

	resp, err := s.doer.Do(feedCtx, engine.HTTPRequest{
		Method:       http.MethodGet,
		URL:          src.URL,
		Headers:      headers,
		AllowedHosts: []string{feedHost},
		NoRedirects:  false,
		Tier:         engine.TierA,
		MaxBodyBytes: MaxFeedBodyBytes,
	})
	if err != nil {
		st, reason := classifyFeedTransportError(err)
		return fetchOutcome{src: src, failStatus: st, failReason: reason}
	}

	if resp.StatusCode == http.StatusNotModified && hasPrev {
		return fetchOutcome{
			src:    src,
			notMod: true,
			entry: CachedFeed{
				URL:          src.URL,
				Name:         src.Name,
				ETag:         headerGetFold(resp.Headers, "ETag"),
				LastModified: headerGetFold(resp.Headers, "Last-Modified"),
				FetchedAt:    now,
			},
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		st, reason := classifyFeedHTTPStatus(resp.StatusCode)
		return fetchOutcome{src: src, failStatus: st, failReason: reason}
	}

	feedTitle, items, parseErr := ParseFeed(resp.Body, src)
	if parseErr != nil {
		return fetchOutcome{
			src:        src,
			failStatus: engine.StatusParseDrift,
			failReason: "invalid feed XML from " + feedHost + ": " + parseErr.Error(),
		}
	}
	name := src.Name
	if name == "" {
		name = feedTitle
	}
	return fetchOutcome{
		src:     src,
		updated: true,
		entry: CachedFeed{
			URL:          src.URL,
			Name:         name,
			ETag:         headerGetFold(resp.Headers, "ETag"),
			LastModified: headerGetFold(resp.Headers, "Last-Modified"),
			FetchedAt:    now,
			Items:        items,
		},
	}
}

func headerGetFold(h http.Header, name string) string {
	if h == nil {
		return ""
	}
	if v := strings.TrimSpace(h.Get(name)); v != "" {
		return v
	}
	for k, vals := range h {
		if strings.EqualFold(k, name) {
			for _, v := range vals {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func (s *Store) collectItems(sources []FeedSource) []Item {
	s.mu.RLock()
	defer s.mu.RUnlock()

	seen := make(map[string]int)
	var out []Item
	for _, src := range sources {
		entry, ok := s.entries[src.URL]
		if !ok || len(entry.Items) == 0 {
			continue
		}
		for _, it := range entry.Items {
			// Apply latest source metadata (name/tags/vertical/license) from current config.
			if strings.TrimSpace(src.Name) != "" {
				it.FeedName = strings.TrimSpace(src.Name)
			}
			if len(src.Tags) > 0 {
				it.FeedTags = append([]string(nil), src.Tags...)
			}
			if strings.TrimSpace(src.License) != "" {
				it.FeedLicense = strings.TrimSpace(src.License)
			}
			it.Vertical = normalizeFeedVertical(src.Vertical)

			key := strings.ToLower(it.URL)
			if idx, exists := seen[key]; exists {
				if it.PublishedAt.After(out[idx].PublishedAt) || (len(it.Summary) > len(out[idx].Summary) && out[idx].PublishedAt.Equal(it.PublishedAt)) {
					out[idx] = it
				}
				continue
			}
			seen[key] = len(out)
			out = append(out, it)
		}
	}
	return out
}

func (s *Store) evictOverflowLocked() {
	if len(s.entries) <= MaxConfiguredFeeds {
		return
	}
	type pair struct {
		url       string
		fetchedAt time.Time
	}
	all := make([]pair, 0, len(s.entries))
	for u, e := range s.entries {
		all = append(all, pair{url: u, fetchedAt: e.FetchedAt})
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].fetchedAt.Before(all[j].fetchedAt)
	})
	drop := len(s.entries) - MaxConfiguredFeeds
	for i := 0; i < drop; i++ {
		delete(s.entries, all[i].url)
	}
}

func (s *Store) snapshotLocked() []CachedFeed {
	out := make([]CachedFeed, 0, len(s.entries))
	for _, e := range s.entries {
		cp := e
		cp.Items = append([]Item(nil), e.Items...)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].URL < out[j].URL })
	return out
}

type diskCachePayload struct {
	Version int          `json:"version"`
	Feeds   []CachedFeed `json:"feeds"`
}

func (s *Store) ensureDiskLoaded() {
	s.mu.RLock()
	loaded := s.diskLoaded
	s.mu.RUnlock()
	if loaded {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.diskLoaded {
		return
	}
	s.diskLoaded = true
	if s.cachePath == "" {
		return
	}
	data, err := readRegularFileBounded(s.cachePath, MaxCacheFileBytes, "feeds cache")
	if err != nil {
		return
	}
	var payload diskCachePayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.Version != cacheSchemaVersion {
		return
	}
	for _, cf := range payload.Feeds {
		if strings.TrimSpace(cf.URL) == "" {
			continue
		}
		if len(cf.Items) > MaxItemsPerFeed {
			cf.Items = cf.Items[:MaxItemsPerFeed]
		}
		s.entries[cf.URL] = cf
	}
	s.evictOverflowLocked()
}

func saveDiskCache(path string, feeds []CachedFeed) error {
	dir := filepath.Dir(path)
	if err := ensureSafeCacheDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil { //nolint:gosec // Refuse symlinked cache file target.
		if !info.Mode().IsRegular() {
			return serr.New(serr.CodeInvalidRequest, "feeds cache target must be a regular file")
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	raw, err := json.Marshal(diskCachePayload{
		Version: cacheSchemaVersion,
		Feeds:   feeds,
	})
	if err != nil {
		return err
	}
	if int64(len(raw)) > MaxCacheFileBytes {
		return serr.New(serr.CodeBodyTooLarge, "feeds cache exceeds maximum size")
	}

	tmp, err := os.CreateTemp(dir, ".feeds-cache-*.tmp")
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
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil { //nolint:gosec // Atomic rename inside verified directory.
		return err
	}
	cleanup = false
	return nil
}

func ensureSafeCacheDir(dir string) error {
	cleanDir := filepath.Clean(dir)
	cleanTmp := filepath.Clean(os.TempDir())
	for cur := cleanDir; cur != ""; {
		if cleanTmp != "" && cur == cleanTmp {
			break
		}
		if runtime.GOOS == "darwin" && (cur == "/var" || cur == "/tmp" || cur == "/etc") {
			break
		}
		info, err := os.Lstat(cur) //nolint:gosec // Validating directory ancestors against symlinks.
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return serr.New(serr.CodeInvalidRequest, "refusing symlinked cache directory: "+cur)
			}
			if !info.IsDir() {
				return serr.New(serr.CodeInvalidRequest, "cache parent is not a directory: "+cur)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(cleanDir) //nolint:gosec // Verified directory creation.
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return serr.New(serr.CodeInvalidRequest, "cache directory must be a real directory")
	}
	return nil
}

func classifyFeedTransportError(err error) (engine.Status, string) {
	msg := serr.SanitizeErrorMessage(err.Error())
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return engine.StatusTimeout, msg
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return engine.StatusTimeout, msg
	}
	if code, ok := serr.CodeOf(err); ok {
		switch code {
		case serr.CodeUpstreamTimeout:
			return engine.StatusTimeout, msg
		case serr.CodeQueueTimeout, serr.CodeRateLimited:
			return engine.StatusRateLimited, msg
		case serr.CodeForbiddenHost, serr.CodeSSRFBlocked:
			return engine.StatusBlocked, msg
		default:
			return engine.StatusError, msg
		}
	}
	return engine.StatusError, msg
}

func classifyFeedHTTPStatus(code int) (engine.Status, string) {
	switch code {
	case http.StatusTooManyRequests:
		return engine.StatusRateLimited, "feed upstream rate limited (HTTP 429)"
	case http.StatusUnauthorized:
		return engine.StatusBlocked, "feed upstream unauthorized (HTTP 401)"
	case http.StatusForbidden:
		return engine.StatusBlocked, "feed upstream forbidden (HTTP 403)"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return engine.StatusTimeout, "feed upstream timeout (HTTP " + strconv.Itoa(code) + ")"
	default:
		return engine.StatusError, "feed upstream HTTP " + strconv.Itoa(code)
	}
}
