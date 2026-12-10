// Package metrics captures thread-safe operational counters and durations
// without storing raw queries or secrets, exporting Prometheus text format.
package metrics

import (
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/webtile-oss/search/internal/engine"
)

type counterAndDuration struct {
	count   atomic.Int64
	durNano atomic.Int64
}

type searchKey struct {
	vertical string
	verdict  string
	cacheHit string
}

type engineKey struct {
	engineID string
	tier     string
	status   string
}

type lookupKey struct {
	kind     string
	status   string
	cacheHit string
}

// Registry implements engine.MetricsRecorder using atomic counters and exposes
// a Prometheus text exposition Handler. It never records raw queries or API keys.
type Registry struct {
	searches sync.Map // searchKey -> *counterAndDuration
	engines  sync.Map // engineKey -> *counterAndDuration
	lookups  sync.Map // lookupKey -> *counterAndDuration
	circuits sync.Map // string (engineID) -> *atomic.Int64 (0=closed, 1=half_open, 2=open)
}

var _ engine.MetricsRecorder = (*Registry)(nil)

// New returns an initialized Registry ready for concurrent recording.
func New() *Registry {
	return &Registry{}
}

// RecordSearch increments search counters and duration totals for the given labels.
func (r *Registry) RecordSearch(vertical engine.Vertical, verdict engine.Verdict, duration time.Duration, cacheHit bool) {
	k := searchKey{
		vertical: string(vertical),
		verdict:  string(verdict),
		cacheHit: strconv.FormatBool(cacheHit),
	}
	recordCD(&r.searches, k, duration)
}

// RecordEngine increments per-engine dispatch counters and duration totals.
func (r *Registry) RecordEngine(engineID string, tier engine.Tier, status engine.Status, duration time.Duration) {
	k := engineKey{
		engineID: engineID,
		tier:     string(tier),
		status:   string(status),
	}
	recordCD(&r.engines, k, duration)
}

// RecordLookup increments direct entity lookup counters and duration totals.
func (r *Registry) RecordLookup(kind engine.LookupKind, status engine.LookupStatus, duration time.Duration, cacheHit bool) {
	k := lookupKey{
		kind:     string(kind),
		status:   string(status),
		cacheHit: strconv.FormatBool(cacheHit),
	}
	recordCD(&r.lookups, k, duration)
}

// RecordCircuitState updates the current circuit-breaker state gauge for engineID.
func (r *Registry) RecordCircuitState(engineID, state string) {
	val := int64(0)
	switch state {
	case "half_open":
		val = 1
	case "open":
		val = 2
	}
	if existing, ok := r.circuits.Load(engineID); ok {
		existing.(*atomic.Int64).Store(val)
		return
	}
	g := &atomic.Int64{}
	g.Store(val)
	actual, loaded := r.circuits.LoadOrStore(engineID, g)
	if loaded {
		actual.(*atomic.Int64).Store(val)
	}
}

func recordCD(m *sync.Map, key any, d time.Duration) {
	ns := max(d.Nanoseconds(), 0)
	if existing, ok := m.Load(key); ok {
		cd := existing.(*counterAndDuration)
		cd.count.Add(1)
		cd.durNano.Add(ns)
		return
	}
	cd := &counterAndDuration{}
	actual, _ := m.LoadOrStore(key, cd)
	target := actual.(*counterAndDuration)
	target.count.Add(1)
	target.durNano.Add(ns)
}

// Handler returns an http.Handler serving metrics in Prometheus text exposition format (0.0.4).
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodHead {
			return
		}
		_, _ = w.Write([]byte(r.Render()))
	})
}

// Render formats all recorded metrics in Prometheus text exposition format.
func (r *Registry) Render() string {
	var b strings.Builder

	r.renderSearches(&b)
	r.renderEngines(&b)
	r.renderLookups(&b)
	r.renderCircuits(&b)

	b.WriteString("# HELP webtile_search_process_goroutines Number of active Go goroutines.\n")
	b.WriteString("# TYPE webtile_search_process_goroutines gauge\n")
	fmt.Fprintf(&b, "webtile_search_process_goroutines %d\n", runtime.NumGoroutine())

	return b.String()
}

func (r *Registry) renderSearches(b *strings.Builder) {
	type row struct {
		key   searchKey
		count int64
		ns    int64
	}
	var rows []row
	r.searches.Range(func(k, v any) bool {
		cd := v.(*counterAndDuration)
		rows = append(rows, row{key: k.(searchKey), count: cd.count.Load(), ns: cd.durNano.Load()})
		return true
	})
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key.vertical != rows[j].key.vertical {
			return rows[i].key.vertical < rows[j].key.vertical
		}
		if rows[i].key.verdict != rows[j].key.verdict {
			return rows[i].key.verdict < rows[j].key.verdict
		}
		return rows[i].key.cacheHit < rows[j].key.cacheHit
	})

	b.WriteString("# HELP webtile_search_requests_total Total search requests by vertical, verdict, and cache hit.\n")
	b.WriteString("# TYPE webtile_search_requests_total counter\n")
	for _, row := range rows {
		fmt.Fprintf(b, "webtile_search_requests_total{vertical=%q,verdict=%q,cache_hit=%q} %d\n",
			escapeLabel(row.key.vertical), escapeLabel(row.key.verdict), escapeLabel(row.key.cacheHit), row.count)
	}

	b.WriteString("# HELP webtile_search_request_duration_seconds Search request duration in seconds.\n")
	b.WriteString("# TYPE webtile_search_request_duration_seconds summary\n")
	for _, row := range rows {
		labels := fmt.Sprintf("vertical=%q,verdict=%q,cache_hit=%q",
			escapeLabel(row.key.vertical), escapeLabel(row.key.verdict), escapeLabel(row.key.cacheHit))
		fmt.Fprintf(b, "webtile_search_request_duration_seconds_sum{%s} %.6f\n", labels, float64(row.ns)/1e9)
		fmt.Fprintf(b, "webtile_search_request_duration_seconds_count{%s} %d\n", labels, row.count)
	}
}

func (r *Registry) renderEngines(b *strings.Builder) {
	type row struct {
		key   engineKey
		count int64
		ns    int64
	}
	var rows []row
	r.engines.Range(func(k, v any) bool {
		cd := v.(*counterAndDuration)
		rows = append(rows, row{key: k.(engineKey), count: cd.count.Load(), ns: cd.durNano.Load()})
		return true
	})
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key.engineID != rows[j].key.engineID {
			return rows[i].key.engineID < rows[j].key.engineID
		}
		if rows[i].key.tier != rows[j].key.tier {
			return rows[i].key.tier < rows[j].key.tier
		}
		return rows[i].key.status < rows[j].key.status
	})

	b.WriteString("# HELP webtile_search_engine_requests_total Total upstream engine dispatches by engine, tier, and status.\n")
	b.WriteString("# TYPE webtile_search_engine_requests_total counter\n")
	for _, row := range rows {
		fmt.Fprintf(b, "webtile_search_engine_requests_total{engine=%q,tier=%q,status=%q} %d\n",
			escapeLabel(row.key.engineID), escapeLabel(row.key.tier), escapeLabel(row.key.status), row.count)
	}

	b.WriteString("# HELP webtile_search_engine_duration_seconds Upstream engine dispatch duration in seconds.\n")
	b.WriteString("# TYPE webtile_search_engine_duration_seconds summary\n")
	for _, row := range rows {
		labels := fmt.Sprintf("engine=%q,tier=%q,status=%q",
			escapeLabel(row.key.engineID), escapeLabel(row.key.tier), escapeLabel(row.key.status))
		fmt.Fprintf(b, "webtile_search_engine_duration_seconds_sum{%s} %.6f\n", labels, float64(row.ns)/1e9)
		fmt.Fprintf(b, "webtile_search_engine_duration_seconds_count{%s} %d\n", labels, row.count)
	}
}

func (r *Registry) renderLookups(b *strings.Builder) {
	type row struct {
		key   lookupKey
		count int64
		ns    int64
	}
	var rows []row
	r.lookups.Range(func(k, v any) bool {
		cd := v.(*counterAndDuration)
		rows = append(rows, row{key: k.(lookupKey), count: cd.count.Load(), ns: cd.durNano.Load()})
		return true
	})
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key.kind != rows[j].key.kind {
			return rows[i].key.kind < rows[j].key.kind
		}
		if rows[i].key.status != rows[j].key.status {
			return rows[i].key.status < rows[j].key.status
		}
		return rows[i].key.cacheHit < rows[j].key.cacheHit
	})

	b.WriteString("# HELP webtile_search_lookup_requests_total Total direct entity lookups by kind, status, and cache hit.\n")
	b.WriteString("# TYPE webtile_search_lookup_requests_total counter\n")
	for _, row := range rows {
		fmt.Fprintf(b, "webtile_search_lookup_requests_total{kind=%q,status=%q,cache_hit=%q} %d\n",
			escapeLabel(row.key.kind), escapeLabel(row.key.status), escapeLabel(row.key.cacheHit), row.count)
	}

	b.WriteString("# HELP webtile_search_lookup_duration_seconds Direct lookup duration in seconds.\n")
	b.WriteString("# TYPE webtile_search_lookup_duration_seconds summary\n")
	for _, row := range rows {
		labels := fmt.Sprintf("kind=%q,status=%q,cache_hit=%q",
			escapeLabel(row.key.kind), escapeLabel(row.key.status), escapeLabel(row.key.cacheHit))
		fmt.Fprintf(b, "webtile_search_lookup_duration_seconds_sum{%s} %.6f\n", labels, float64(row.ns)/1e9)
		fmt.Fprintf(b, "webtile_search_lookup_duration_seconds_count{%s} %d\n", labels, row.count)
	}
}

func (r *Registry) renderCircuits(b *strings.Builder) {
	type row struct {
		engineID string
		state    int64
	}
	var rows []row
	r.circuits.Range(func(k, v any) bool {
		rows = append(rows, row{engineID: k.(string), state: v.(*atomic.Int64).Load()})
		return true
	})
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].engineID < rows[j].engineID
	})

	b.WriteString("# HELP webtile_search_circuit_state Current circuit breaker state per engine (0=closed, 1=half_open, 2=open).\n")
	b.WriteString("# TYPE webtile_search_circuit_state gauge\n")
	for _, row := range rows {
		fmt.Fprintf(b, "webtile_search_circuit_state{engine=%q} %d\n", escapeLabel(row.engineID), row.state)
	}
}

func escapeLabel(s string) string {
	return strings.ReplaceAll(s, "\n", " ")
}
