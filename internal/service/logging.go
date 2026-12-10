// Package service provides application-level wrappers around engine.Service,
// including privacy-preserving structured query logging.
package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const (
	// hmacKeyBytes is the 256-bit per-process random HMAC key size (M11).
	hmacKeyBytes = 32
	// hmacHexLen is the truncated hex length of query_hmac in logs.
	hmacHexLen = 16
	// maxLoggedQueryRunes bounds raw query/target text when LogQueries is true.
	maxLoggedQueryRunes = 128
)

// LoggingService wraps an engine.Service with privacy-preserving structured slog logging.
// When LogQueries is false (the default), raw queries and lookup targets are never logged;
// instead, a 16-char hex HMAC-SHA256 computed with a per-process random 32-byte key is emitted.
type LoggingService struct {
	next       engine.Service
	logger     *slog.Logger
	logQueries bool
	hmacKey    []byte
}

var _ engine.Service = (*LoggingService)(nil)

// NewLoggingService constructs a LoggingService wrapping next with a per-process random 32-byte HMAC key.
// If logger is nil, slog.Default() is used.
func NewLoggingService(next engine.Service, cfg config.Config, logger *slog.Logger) *LoggingService {
	if logger == nil {
		logger = slog.Default()
	}
	key := make([]byte, hmacKeyBytes)
	if _, err := rand.Read(key); err != nil {
		panic("service: crypto/rand failed: " + err.Error())
	}
	return &LoggingService{
		next:       next,
		logger:     logger,
		logQueries: cfg.LogQueries,
		hmacKey:    key,
	}
}

// Search delegates to the underlying service and logs privacy-safe structured telemetry.
func (s *LoggingService) Search(ctx context.Context, q engine.Query) (engine.SearchResult, error) {
	if s.next == nil {
		return engine.SearchResult{}, serr.New(serr.CodeInternal, "search service backend is nil")
	}
	start := time.Now()
	res, err := s.next.Search(ctx, q)
	durMs := time.Since(start).Milliseconds()

	attrs := make([]slog.Attr, 0, 8)
	attrs = append(attrs,
		slog.String("query_hmac", s.hmacHex(q.Query)),
		slog.String("vertical", string(q.Vertical)),
		slog.Int64("duration_ms", durMs),
	)
	if s.logQueries {
		attrs = append(attrs, slog.String("query", truncateUTF8(q.Query, maxLoggedQueryRunes)))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
		s.logFailure(ctx, "search failed", err, attrs)
		return res, err
	}
	attrs = append(attrs,
		slog.String("status", string(res.Status)),
		slog.Int("results", len(res.Results)),
		slog.Bool("cache_hit", res.CacheHit),
	)
	s.logger.LogAttrs(ctx, slog.LevelInfo, "search completed", attrs...)
	return res, nil
}

// SearchBatch delegates to the underlying service and logs privacy-safe batch telemetry.
func (s *LoggingService) SearchBatch(ctx context.Context, req engine.BatchRequest) (engine.BatchResult, error) {
	if s.next == nil {
		return engine.BatchResult{}, serr.New(serr.CodeInternal, "search service backend is nil")
	}
	start := time.Now()
	res, err := s.next.SearchBatch(ctx, req)
	durMs := time.Since(start).Milliseconds()

	hmacs := make([]string, len(req.Queries))
	for i, item := range req.Queries {
		hmacs[i] = s.hmacHex(item.Query)
	}
	attrs := make([]slog.Attr, 0, 10)
	attrs = append(attrs,
		slog.Int("count", len(req.Queries)),
		slog.String("query_hmacs", strings.Join(hmacs, ",")),
		slog.String("vertical", string(req.Vertical)),
		slog.Int64("duration_ms", durMs),
	)
	if s.logQueries {
		queries := make([]string, len(req.Queries))
		for i, item := range req.Queries {
			queries[i] = truncateUTF8(item.Query, maxLoggedQueryRunes)
		}
		attrs = append(attrs, slog.Any("queries", queries))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
		s.logFailure(ctx, "search_batch failed", err, attrs)
		return res, err
	}
	attrs = append(attrs,
		slog.Int("succeeded", res.Succeeded),
		slog.Int("partial", res.Partial),
		slog.Int("failed", res.Failed),
		slog.Bool("spilled_to_files", res.SpilledToFiles),
	)
	s.logger.LogAttrs(ctx, slog.LevelInfo, "search_batch completed", attrs...)
	return res, nil
}

// Lookup delegates to the underlying service and logs privacy-safe lookup telemetry.
func (s *LoggingService) Lookup(ctx context.Context, req engine.LookupRequest) (engine.LookupResult, error) {
	if s.next == nil {
		return engine.LookupResult{}, serr.New(serr.CodeInternal, "search service backend is nil")
	}
	start := time.Now()
	res, err := s.next.Lookup(ctx, req)
	durMs := time.Since(start).Milliseconds()

	attrs := make([]slog.Attr, 0, 9)
	attrs = append(attrs,
		slog.String("kind", string(req.Kind)),
		slog.String("ecosystem", req.Ecosystem),
		slog.String("target_hmac", s.hmacHex(req.Target)),
		slog.Int64("duration_ms", durMs),
	)
	if s.logQueries {
		attrs = append(attrs, slog.String("target", truncateUTF8(req.Target, maxLoggedQueryRunes)))
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
		s.logFailure(ctx, "lookup failed", err, attrs)
		return res, err
	}
	attrs = append(attrs,
		slog.String("status", string(res.Status)),
		slog.String("source_engine", res.SourceEngine),
		slog.Bool("cache_hit", res.CacheHit),
	)
	s.logger.LogAttrs(ctx, slog.LevelInfo, "lookup completed", attrs...)
	return res, nil
}

// Engines delegates to the underlying service.
func (s *LoggingService) Engines(ctx context.Context, vertical engine.Vertical) (engine.EnginesResult, error) {
	if s.next == nil {
		return engine.EnginesResult{}, serr.New(serr.CodeInternal, "search service backend is nil")
	}
	res, err := s.next.Engines(ctx, vertical)
	if err != nil {
		s.logFailure(ctx, "engines failed", err, []slog.Attr{
			slog.String("vertical", string(vertical)),
			slog.String("error", err.Error()),
		})
		return res, err
	}
	s.logger.LogAttrs(ctx, slog.LevelDebug, "engines listed",
		slog.String("vertical", string(vertical)),
		slog.Int("count", len(res.Engines)),
	)
	return res, nil
}

// Readiness delegates to the underlying service.
func (s *LoggingService) Readiness(ctx context.Context) engine.ReadinessInfo {
	if s.next == nil {
		return engine.ReadinessInfo{Ready: false}
	}
	return s.next.Readiness(ctx)
}

func (s *LoggingService) logFailure(ctx context.Context, msg string, err error, attrs []slog.Attr) {
	level := slog.LevelWarn
	if errors.Is(err, context.Canceled) {
		level = slog.LevelDebug
	}
	s.logger.LogAttrs(ctx, level, msg, attrs...)
}

func (s *LoggingService) hmacHex(value string) string {
	mac := hmac.New(sha256.New, s.hmacKey)
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))[:hmacHexLen]
}

// truncateUTF8 shortens s to at most maxRunes runes without splitting a UTF-8 sequence.
func truncateUTF8(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx] + "..."
		}
		count++
	}
	return s
}
