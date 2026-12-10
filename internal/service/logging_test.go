package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/webtile-oss/search/internal/config"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

type fakeService struct {
	searchRes  engine.SearchResult
	searchErr  error
	batchRes   engine.BatchResult
	batchErr   error
	lookupRes  engine.LookupResult
	lookupErr  error
	enginesRes engine.EnginesResult
	enginesErr error
	readiness  engine.ReadinessInfo
}

func (f *fakeService) Search(_ context.Context, _ engine.Query) (engine.SearchResult, error) {
	return f.searchRes, f.searchErr
}

func (f *fakeService) SearchBatch(_ context.Context, _ engine.BatchRequest) (engine.BatchResult, error) {
	return f.batchRes, f.batchErr
}

func (f *fakeService) Lookup(_ context.Context, _ engine.LookupRequest) (engine.LookupResult, error) {
	return f.lookupRes, f.lookupErr
}

func (f *fakeService) Engines(_ context.Context, _ engine.Vertical) (engine.EnginesResult, error) {
	return f.enginesRes, f.enginesErr
}

func (f *fakeService) Readiness(_ context.Context) engine.ReadinessInfo {
	return f.readiness
}

func newBufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func TestLoggingServiceOmitsRawQueryByDefault(t *testing.T) {
	t.Parallel()

	const secretQuery = "confidential internal project auth token"
	const secretTarget = "private-scope/secret-pkg"

	var buf bytes.Buffer
	cfg := config.Default()
	cfg.LogQueries = false
	fake := &fakeService{
		searchRes: engine.SearchResult{Status: engine.VerdictOK, Query: secretQuery, Results: []engine.ResultItem{{Rank: 1}}},
		batchRes:  engine.BatchResult{Succeeded: 1},
		lookupRes: engine.LookupResult{Status: engine.LookupStatusOK, Kind: engine.LookupKindPackage, Target: secretTarget, SourceEngine: "npm"},
	}

	svc := NewLoggingService(fake, cfg, newBufferLogger(&buf))

	if _, err := svc.Search(t.Context(), engine.Query{Query: secretQuery, Vertical: engine.VerticalCode}); err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if _, err := svc.SearchBatch(t.Context(), engine.BatchRequest{
		Queries: []engine.BatchQueryItem{{Query: secretQuery}},
	}); err != nil {
		t.Fatalf("SearchBatch failed: %v", err)
	}
	if _, err := svc.Lookup(t.Context(), engine.LookupRequest{
		Kind:      engine.LookupKindPackage,
		Ecosystem: "npm",
		Target:    secretTarget,
	}); err != nil {
		t.Fatalf("Lookup failed: %v", err)
	}

	rawLogs := buf.String()
	if strings.Contains(rawLogs, secretQuery) {
		t.Fatalf("default logs leaked raw query: %s", rawLogs)
	}
	if strings.Contains(rawLogs, secretTarget) {
		t.Fatalf("default logs leaked raw lookup target: %s", rawLogs)
	}

	// Must never be unsalted SHA-256.
	rawSum := sha256.Sum256([]byte(secretQuery))
	unsaltedPrefix := hex.EncodeToString(rawSum[:])[:16]
	if strings.Contains(rawLogs, unsaltedPrefix) {
		t.Fatalf("logs used unsalted SHA-256 instead of keyed HMAC: %s", rawLogs)
	}

	// Parse first log line and verify query_hmac is 16 hex chars and no "query" field exists.
	lines := strings.Split(strings.TrimSpace(rawLogs), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 log lines, got %d: %s", len(lines), rawLogs)
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if _, hasQuery := entry["query"]; hasQuery {
		t.Fatalf("unexpected raw 'query' field in default logs: %v", entry)
	}
	mac, ok := entry["query_hmac"].(string)
	if !ok || len(mac) != 16 {
		t.Fatalf("expected 16-char query_hmac, got %#v", entry["query_hmac"])
	}
	if _, err := hex.DecodeString(mac); err != nil {
		t.Fatalf("query_hmac is not valid hex: %q (%v)", mac, err)
	}
}

func TestLoggingServicePerProcessHMACDiffersAcrossInstances(t *testing.T) {
	t.Parallel()

	const query = "golang stdlib net/http"
	cfg := config.Default()
	fake := &fakeService{searchRes: engine.SearchResult{Status: engine.VerdictOK}}

	var buf1, buf2 bytes.Buffer
	svc1 := NewLoggingService(fake, cfg, newBufferLogger(&buf1))
	svc2 := NewLoggingService(fake, cfg, newBufferLogger(&buf2))

	if _, err := svc1.Search(t.Context(), engine.Query{Query: query}); err != nil {
		t.Fatalf("svc1 Search: %v", err)
	}
	if _, err := svc1.Search(t.Context(), engine.Query{Query: query}); err != nil {
		t.Fatalf("svc1 Search 2: %v", err)
	}
	if _, err := svc2.Search(t.Context(), engine.Query{Query: query}); err != nil {
		t.Fatalf("svc2 Search: %v", err)
	}

	extractHMAC := func(line string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		v, _ := m["query_hmac"].(string)
		return v
	}

	lines1 := strings.Split(strings.TrimSpace(buf1.String()), "\n")
	if len(lines1) != 2 {
		t.Fatalf("expected 2 lines for svc1, got %d", len(lines1))
	}
	mac1a := extractHMAC(lines1[0])
	mac1b := extractHMAC(lines1[1])
	if mac1a != mac1b {
		t.Fatalf("expected deterministic HMAC within same instance, got %q vs %q", mac1a, mac1b)
	}

	mac2 := extractHMAC(strings.TrimSpace(buf2.String()))
	if mac1a == mac2 {
		t.Fatalf("expected different per-process HMAC across instances, both got %q", mac1a)
	}
}

func TestLoggingServiceLogQueriesTruncatesSafely(t *testing.T) {
	t.Parallel()

	longQuery := strings.Repeat("こんにちは", 50) // 250 runes > 128
	var buf bytes.Buffer
	cfg := config.Default()
	cfg.LogQueries = true
	fake := &fakeService{
		searchRes:  engine.SearchResult{Status: engine.VerdictOK},
		enginesRes: engine.EnginesResult{Version: "1.0.0"},
		readiness:  engine.ReadinessInfo{Ready: true, EgressMode: "direct"},
	}

	svc := NewLoggingService(fake, cfg, newBufferLogger(&buf))
	if _, err := svc.Search(t.Context(), engine.Query{Query: longQuery}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if _, err := svc.Engines(t.Context(), engine.VerticalCode); err != nil {
		t.Fatalf("Engines: %v", err)
	}
	if r := svc.Readiness(t.Context()); !r.Ready {
		t.Fatalf("Readiness = %+v, want Ready", r)
	}

	var entry map[string]any
	firstLine := strings.Split(strings.TrimSpace(buf.String()), "\n")[0]
	if err := json.Unmarshal([]byte(firstLine), &entry); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	logged, ok := entry["query"].(string)
	if !ok {
		t.Fatalf("expected query field when LogQueries=true, got %v", entry)
	}
	if !strings.HasSuffix(logged, "...") || len([]rune(logged)) != maxLoggedQueryRunes+3 {
		t.Fatalf("expected truncated query of %d runes + '...', got %d runes (%q)", maxLoggedQueryRunes, len([]rune(logged)), logged)
	}
}

func TestLoggingServiceNilBackendAndErrorPropagation(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	nilSvc := NewLoggingService(nil, config.Default(), newBufferLogger(&buf))
	if _, err := nilSvc.Search(t.Context(), engine.Query{Query: "go"}); err == nil {
		t.Fatal("expected error for nil backend")
	}
	if _, err := nilSvc.SearchBatch(t.Context(), engine.BatchRequest{}); err == nil {
		t.Fatal("expected error for nil backend")
	}
	if _, err := nilSvc.Lookup(t.Context(), engine.LookupRequest{}); err == nil {
		t.Fatal("expected error for nil backend")
	}
	if _, err := nilSvc.Engines(t.Context(), engine.VerticalAuto); err == nil {
		t.Fatal("expected error for nil backend")
	}
	if r := nilSvc.Readiness(t.Context()); r.Ready {
		t.Fatal("expected Ready=false for nil backend")
	}

	wantErr := serr.New(serr.CodeInvalidRequest, "bad input")
	errSvc := NewLoggingService(&fakeService{searchErr: wantErr}, config.Default(), newBufferLogger(&buf))
	if _, err := errSvc.Search(t.Context(), engine.Query{Query: "test"}); err == nil {
		t.Fatal("expected error propagation")
	}
}
