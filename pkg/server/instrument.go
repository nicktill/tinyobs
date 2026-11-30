package server

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// requestBuckets are latency bounds in seconds, from a cached label lookup
// to a range query near the engine's 30s timeout.
var requestBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// httpMetrics records request latency and status per route, the way
// Prometheus's prometheus_http_request_duration_seconds does. Routes are the
// ServeMux patterns, so the label set is fixed by the code, not by clients.
type httpMetrics struct {
	mu     sync.Mutex
	byPath map[string]*latency
	codes  map[[2]string]uint64 // {handler, code} → requests
}

type latency struct {
	buckets []uint64 // cumulative counts are computed when written
	sum     float64
	count   uint64
}

func newHTTPMetrics() *httpMetrics {
	return &httpMetrics{byPath: map[string]*latency{}, codes: map[[2]string]uint64{}}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Flush keeps streaming responses working through the wrapper.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// wrap instruments every request that mux routes.
func (m *httpMetrics) wrap(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		mux.ServeHTTP(rec, r)
		// ServeMux sets r.Pattern on the request it routes. Unmatched
		// requests (404s, scanners) share one label value.
		handler := r.Pattern
		if i := strings.IndexByte(handler, ' '); i >= 0 {
			handler = handler[i+1:]
		}
		if handler == "" {
			handler = "other"
		}
		if strings.HasPrefix(handler, "/web/") {
			handler = "/web/"
		}
		code := rec.code
		if code == 0 {
			code = http.StatusOK
		}
		m.observe(handler, code, time.Since(start).Seconds())
	})
}

func (m *httpMetrics) observe(handler string, code int, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.byPath[handler]
	if l == nil {
		l = &latency{buckets: make([]uint64, len(requestBuckets))}
		m.byPath[handler] = l
	}
	for i, b := range requestBuckets {
		if seconds <= b {
			l.buckets[i]++
			break
		}
	}
	l.sum += seconds
	l.count++
	m.codes[[2]string{handler, fmt.Sprint(code)}]++
}

// write emits the metrics in the text exposition format.
func (m *httpMetrics) write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	const dur = "tinyobs_http_request_duration_seconds"
	fmt.Fprintf(w, "# HELP %s Latency of HTTP requests, by route.\n# TYPE %s histogram\n", dur, dur)
	handlers := make([]string, 0, len(m.byPath))
	for h := range m.byPath {
		handlers = append(handlers, h)
	}
	sort.Strings(handlers)
	for _, h := range handlers {
		l := m.byPath[h]
		var cum uint64
		for i, b := range requestBuckets {
			cum += l.buckets[i]
			fmt.Fprintf(w, "%s_bucket{handler=%q,le=\"%g\"} %d\n", dur, h, b, cum)
		}
		fmt.Fprintf(w, "%s_bucket{handler=%q,le=\"+Inf\"} %d\n", dur, h, l.count)
		fmt.Fprintf(w, "%s_sum{handler=%q} %g\n%s_count{handler=%q} %d\n", dur, h, l.sum, dur, h, l.count)
	}

	const reqs = "tinyobs_http_requests_total"
	fmt.Fprintf(w, "# HELP %s HTTP requests, by route and status code.\n# TYPE %s counter\n", reqs, reqs)
	keys := make([][2]string, 0, len(m.codes))
	for k := range m.codes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for _, k := range keys {
		fmt.Fprintf(w, "%s{code=%q,handler=%q} %d\n", reqs, k[1], k[0], m.codes[k])
	}
}

// retentionStats tracks the retention loop. If retention stops working, disk
// grows without bound; these are what to alert on.
type retentionStats struct {
	mu          sync.Mutex
	lastSuccess time.Time
	lastSeconds float64
	failures    uint64
}

func (r *retentionStats) record(took time.Duration, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.failures++
		return
	}
	r.lastSuccess, r.lastSeconds = time.Now(), took.Seconds()
}

func (r *retentionStats) write(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lastSuccess.IsZero() {
		fmt.Fprintf(w, "# HELP tinyobs_retention_last_success_timestamp_seconds When retention last completed.\n# TYPE tinyobs_retention_last_success_timestamp_seconds gauge\ntinyobs_retention_last_success_timestamp_seconds %d\n", r.lastSuccess.Unix())
		fmt.Fprintf(w, "# HELP tinyobs_retention_duration_seconds How long the last successful retention pass took.\n# TYPE tinyobs_retention_duration_seconds gauge\ntinyobs_retention_duration_seconds %g\n", r.lastSeconds)
	}
	fmt.Fprintf(w, "# HELP tinyobs_retention_failures_total Retention passes that failed.\n# TYPE tinyobs_retention_failures_total counter\ntinyobs_retention_failures_total %d\n", r.failures)
}
