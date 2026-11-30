package scrape

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nicktill/tinyobs/pkg/config"
	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/promql"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

// fakeTarget serves whatever body and status it was last given.
type fakeTarget struct {
	mu     sync.Mutex
	body   string
	status int
	srv    *httptest.Server
	header http.Header
}

func newFakeTarget(t *testing.T, body string) *fakeTarget {
	f := &fakeTarget{body: body, status: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.header = r.Header.Clone()
		w.WriteHeader(f.status)
		fmt.Fprint(w, f.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTarget) set(status int, body string) {
	f.mu.Lock()
	f.status, f.body = status, body
	f.mu.Unlock()
}

func (f *fakeTarget) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

type harness struct {
	t   *testing.T
	db  *tsdb.DB
	eng *promql.Engine
	m   *Manager
}

func newHarness(t *testing.T, yaml string) *harness {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	db, err := tsdb.Open(tsdb.Options{InMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &harness{t: t, db: db, eng: promql.NewEngine(db, promql.EngineOptions{}), m: NewManager(db, cfg, "test", nil)}
}

func (h *harness) scrapeAt(ts time.Time) {
	for _, tg := range h.m.targets {
		tg.scrapeAndStore(context.Background(), h.db, h.m.log, ts)
	}
}

// query returns `labels value` lines for an instant query, sorted.
func (h *harness) query(q string, ts time.Time) []string {
	h.t.Helper()
	v, err := h.eng.Instant(context.Background(), q, ts)
	if err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
	var out []string
	for _, s := range v.(promql.Vector) {
		out = append(out, fmt.Sprintf("%s %g", s.Metric, s.F))
	}
	return out
}

func job(addr, extra string) string {
	return fmt.Sprintf("scrape_configs:\n  - job_name: app\n%s    static_configs: [{targets: ['%s'], labels: {env: dev}}]\n", extra, addr)
}

var t0 = time.UnixMilli(1_700_000_000_000)

func TestScrapeStoresSamplesWithTargetLabels(t *testing.T) {
	f := newFakeTarget(t, "# HELP jobs_total Jobs run.\n# TYPE jobs_total counter\njobs_total{kind=\"a\"} 3\n")
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)

	inst := f.addr()
	if got, want := h.query("jobs_total", t0), fmt.Sprintf(`jobs_total{env="dev", instance=%q, job="app", kind="a"} 3`, inst); len(got) != 1 || got[0] != want {
		t.Errorf("got %v, want %s", got, want)
	}
	if got := h.query("up", t0); len(got) != 1 || !strings.HasSuffix(got[0], " 1") {
		t.Errorf("up = %v", got)
	}
	if got := h.query("scrape_samples_scraped", t0); len(got) != 1 || !strings.HasSuffix(got[0], " 1") {
		t.Errorf("scrape_samples_scraped = %v", got)
	}
	if md := h.db.Metadata()["jobs_total"]; md.Type != "counter" || md.Help != "Jobs run." {
		t.Errorf("metadata = %+v", md)
	}
	if f.header.Get("Accept") == "" || f.header.Get("X-Prometheus-Scrape-Timeout-Seconds") != "10" {
		t.Errorf("request headers: %v", f.header)
	}
	st := h.m.Targets()[0]
	if st.Health != HealthUp || st.LastError != "" || st.LastSamples != 1 || st.Labels.Get("instance") != inst {
		t.Errorf("status = %+v", st)
	}
}

// The point of staleness markers: a series that disappears from a target
// stops being returned at the next scrape, not five minutes later.
func TestDisappearedSeriesGoStaleImmediately(t *testing.T) {
	f := newFakeTarget(t, "a 1\nb 1\n")
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)
	f.set(200, "a 2\n")
	t1 := t0.Add(15 * time.Second)
	h.scrapeAt(t1)

	if got := h.query("b", t1); len(got) != 0 {
		t.Errorf("b should be stale at the next scrape, got %v", got)
	}
	if got := h.query("a", t1); len(got) != 1 {
		t.Errorf("a should still be present, got %v", got)
	}
	// Without the marker, lookback would still have returned b here.
	if got := h.query("b", t1.Add(-time.Millisecond)); len(got) != 1 {
		t.Errorf("b before the marker = %v", got)
	}
}

func TestFailedScrapeMarksTargetDownAndSeriesStale(t *testing.T) {
	f := newFakeTarget(t, "a 1\n")
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)
	f.set(http.StatusInternalServerError, "boom")
	t1 := t0.Add(15 * time.Second)
	h.scrapeAt(t1)

	if got := h.query("a", t1); len(got) != 0 {
		t.Errorf("series of a failed target should be stale, got %v", got)
	}
	if got := h.query("up == 0", t1); len(got) != 1 {
		t.Errorf("up == 0 should match, got %v", got)
	}
	st := h.m.Targets()[0]
	if st.Health != HealthDown || !strings.Contains(st.LastError, "500") {
		t.Errorf("status = %+v", st)
	}

	// Recovery brings the series back.
	f.set(200, "a 5\n")
	t2 := t1.Add(15 * time.Second)
	h.scrapeAt(t2)
	if got := h.query("a", t2); len(got) != 1 || !strings.HasSuffix(got[0], " 5") {
		t.Errorf("after recovery a = %v", got)
	}
}

func TestMalformedBodyFailsWholeScrape(t *testing.T) {
	f := newFakeTarget(t, "good 1\nbad{ 2\n")
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)
	if got := h.query("good", t0); len(got) != 0 {
		t.Errorf("no part of a malformed scrape should be stored, got %v", got)
	}
	if st := h.m.Targets()[0]; st.Health != HealthDown || !strings.Contains(st.LastError, "line 2") {
		t.Errorf("status = %+v", st)
	}
}

func TestLabelConflicts(t *testing.T) {
	body := "m{job=\"inner\",instance=\"x\"} 1\n"
	f := newFakeTarget(t, body)
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)
	want := fmt.Sprintf(`m{env="dev", exported_instance="x", exported_job="inner", instance=%q, job="app"} 1`, f.addr())
	if got := h.query("m", t0); len(got) != 1 || got[0] != want {
		t.Errorf("got %v, want %s", got, want)
	}

	f2 := newFakeTarget(t, body)
	h2 := newHarness(t, job(f2.addr(), "    honor_labels: true\n"))
	h2.scrapeAt(t0)
	if got := h2.query("m", t0); len(got) != 1 || got[0] != `m{env="dev", instance="x", job="inner"} 1` {
		t.Errorf("honor_labels: got %v", got)
	}
}

func TestSampleLimit(t *testing.T) {
	f := newFakeTarget(t, "a 1\nb 2\nc 3\n")
	h := newHarness(t, job(f.addr(), "    sample_limit: 2\n"))
	h.scrapeAt(t0)
	if got := h.query("a", t0); len(got) != 0 {
		t.Errorf("a scrape over sample_limit stores nothing, got %v", got)
	}
	if st := h.m.Targets()[0]; st.Health != HealthDown || !strings.Contains(st.LastError, "sample_limit") {
		t.Errorf("status = %+v", st)
	}
}

func TestExplicitTimestamps(t *testing.T) {
	f := newFakeTarget(t, fmt.Sprintf("a 1 %d\n", t0.Add(-time.Second).UnixMilli()))
	h := newHarness(t, job(f.addr(), ""))
	h.scrapeAt(t0)
	got, err := h.db.Select(context.Background(), 0, t0.UnixMilli(), 0, labels.MustNewMatcher(labels.MatchEqual, "__name__", "a"))
	if err != nil || len(got) != 1 || got[0].Samples[0].T != t0.Add(-time.Second).UnixMilli() {
		t.Fatalf("explicit timestamp not honored: %v %v", got, err)
	}
	// Series with explicit timestamps are not stale-marked: the exporter
	// owns their timing (as in Prometheus).
	f.set(200, "")
	h.scrapeAt(t0.Add(15 * time.Second))
	got, _ = h.db.Select(context.Background(), 0, t0.Add(time.Minute).UnixMilli(), 0, labels.MustNewMatcher(labels.MatchEqual, "__name__", "a"))
	if len(got[0].Samples) != 1 {
		t.Errorf("unexpected staleness marker: %v", got[0].Samples)
	}
}

func TestShutdownDoesNotRecordFailure(t *testing.T) {
	f := newFakeTarget(t, "a 1\n")
	h := newHarness(t, job(f.addr(), ""))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.m.targets[0].scrapeAndStore(ctx, h.db, h.m.log, t0)
	if got := h.query("up", t0); len(got) != 0 {
		t.Errorf("a scrape cut short by shutdown must not write up=0, got %v", got)
	}
	if st := h.m.Targets()[0]; st.Health != HealthUnknown {
		t.Errorf("status = %+v", st)
	}
}

// Run drives real loops: targets are scraped on their own and stop with ctx.
func TestManagerRun(t *testing.T) {
	f := newFakeTarget(t, "a 1\n")
	h := newHarness(t, job(f.addr(), "    scrape_interval: 50ms\n"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.m.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for h.m.Targets()[0].Health != HealthUp {
		if time.Now().After(deadline) {
			t.Fatal("target never scraped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestOffsetIsStableAndWithinInterval(t *testing.T) {
	h := newHarness(t, job("localhost:1", ""))
	tg := h.m.targets[0]
	interval := time.Duration(tg.job.ScrapeInterval)
	now := time.Now()
	a, b := tg.offset(now), tg.offset(now.Add(interval))
	if a < 0 || a >= interval || a != b {
		t.Errorf("offsets %v %v for interval %v", a, b, interval)
	}
}
