package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

func TestRegistryRecordAndPrometheusExport(t *testing.T) {
	reg := New()
	reg.RecordSearch(engine.VerticalAuto, engine.VerdictOK, 250*time.Millisecond, false)
	reg.RecordSearch(engine.VerticalAuto, engine.VerdictOK, 10*time.Millisecond, true)
	reg.RecordEngine("ddg", engine.TierB, engine.StatusOK, 150*time.Millisecond)
	reg.RecordLookup(engine.LookupKindPackage, engine.LookupStatusOK, 50*time.Millisecond, false)
	reg.RecordCircuitState("ddg", "open")
	reg.RecordCircuitState("ddg", "closed")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reg.Handler().ServeHTTP(rec, req)

	resp := rec.Result()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("Content-Type = %q", ct)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	body := string(raw)

	for _, want := range []string{
		`# TYPE webtile_search_requests_total counter`,
		`webtile_search_requests_total{vertical="auto",verdict="ok",cache_hit="false"} 1`,
		`webtile_search_requests_total{vertical="auto",verdict="ok",cache_hit="true"} 1`,
		`webtile_search_engine_requests_total{engine="ddg",tier="B",status="ok"} 1`,
		`webtile_search_lookup_requests_total{kind="package",status="ok",cache_hit="false"} 1`,
		`webtile_search_circuit_state{engine="ddg"} 0`,
		`webtile_search_process_goroutines`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q:\n%s", want, body)
		}
	}

	// Non-GET/HEAD rejected with 405.
	postRec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics status = %d, want 405", postRec.Code)
	}
}

func TestRegistryConcurrentRace(t *testing.T) {
	reg := New()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				reg.RecordSearch(engine.VerticalCode, engine.VerdictPartial, 5*time.Millisecond, false)
				reg.RecordEngine("github", engine.TierA, engine.StatusOK, 10*time.Millisecond)
				reg.RecordLookup(engine.LookupKindRepo, engine.LookupStatusOK, 15*time.Millisecond, true)
				reg.RecordCircuitState("github", "half_open")
				_ = reg.Render()
			}
		}()
	}
	wg.Wait()
	if out := reg.Render(); !strings.Contains(out, "webtile_search_circuit_state") {
		t.Fatalf("missing circuit metric in rendered output: %s", out)
	}
}
