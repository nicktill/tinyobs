package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nicktill/tinyobs/pkg/config"
	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/promql"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

var t0 = time.UnixMilli(1_700_000_000_000)

type harness struct {
	t   *testing.T
	db  *tsdb.DB
	eng *promql.Engine
	m   *Manager
}

func writeRules(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rules.yml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func newHarness(t *testing.T, ruleYAML string, n *Notifier) *harness {
	t.Helper()
	groups, err := LoadFiles([]string{writeRules(t, ruleYAML)}, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	db, err := tsdb.Open(tsdb.Options{InMemory: true, Retention: 1000 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	eng := promql.NewEngine(db, promql.EngineOptions{})
	return &harness{t: t, db: db, eng: eng, m: NewManager(db, eng, groups, n, slog.New(slog.NewTextHandler(io.Discard, nil)))}
}

// set stores value v for the series described by the label pairs at ts.
func (h *harness) set(ts time.Time, v float64, kv ...string) {
	h.t.Helper()
	app := h.db.Appender()
	app.Append(labels.FromStrings(kv...), ts.UnixMilli(), v)
	if _, err := app.Commit(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) eval(ts time.Time) {
	for _, g := range h.m.groups {
		h.m.EvalGroup(context.Background(), g, ts)
	}
}

// query returns sorted `labels value` lines for an instant query.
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
	sort.Strings(out)
	return out
}

func (h *harness) rule(name string) RuleStatus {
	for _, g := range h.m.Status() {
		for _, r := range g.Rules {
			if r.Name == name {
				return r
			}
		}
	}
	h.t.Fatalf("no rule %s", name)
	return RuleStatus{}
}

func TestLoadFiles(t *testing.T) {
	path := writeRules(t, `
groups:
  - name: a
    interval: 1m
    rules:
      - record: job:requests:rate5m
        expr: sum by (job) (rate(requests_total[5m]))
        labels: {team: x}
      - alert: Down
        expr: up == 0
        for: 5m
        labels: {severity: "{{ if gt $value 0.0 }}page{{ else }}ticket{{ end }}"}
        annotations: {summary: "{{ $labels.instance }} down"}
  - name: b
    rules:
      - record: one
        expr: "1"
`)
	groups, err := LoadFiles([]string{path}, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Interval != time.Minute || groups[1].Interval != 15*time.Second {
		t.Fatalf("groups = %+v", groups)
	}
	r := groups[0].rules[1]
	if r.Kind != KindAlerting || r.For != 5*time.Minute || r.annotationTmpl["summary"] == nil {
		t.Errorf("alert rule = %+v", r)
	}
	// A glob with no matches is fine (Prometheus allows it); a missing
	// literal file is not.
	if _, err := LoadFiles([]string{filepath.Join(t.TempDir(), "*.yml")}, time.Second); err != nil {
		t.Errorf("empty glob: %v", err)
	}
	if _, err := LoadFiles([]string{"/nonexistent/rules.yml"}, time.Second); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing file: %v", err)
	}
}

func TestLoadFilesErrors(t *testing.T) {
	for _, tc := range []struct{ rules, err string }{
		{"- record: a\n  alert: b\n  expr: x", "both record and alert"},
		{"- expr: x", "needs record or alert"},
		{"- record: a", "expr is required"},
		{"- record: a\n  expr: 'sum(x'", "expr:"},
		{"- record: a\n  expr: x[5m]", "instant vector or scalar"},
		{"- record: a-b\n  expr: x", "invalid metric name"},
		{"- record: a\n  expr: x\n  for: 1m", "for is only valid on alerting rules"},
		{"- record: a\n  expr: x\n  annotations: {s: x}", "annotations are only valid"},
		{"- alert: a\n  expr: x\n  labels: {__x: y}", "invalid label name"},
		{"- alert: a\n  expr: x\n  annotations: {s: '{{ query \"up\" }}'}", "template s"},
		{"- alert: a\n  expr: x\n  keep_firing_for: 5m", "keep_firing_for is not supported"},
	} {
		y := "groups:\n  - name: g\n    rules:\n" + indent(tc.rules, "      ") + "\n"
		_, err := LoadFiles([]string{writeRules(t, y)}, time.Second)
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: error %v, want one containing %q", tc.rules, err, tc.err)
		}
	}
	_, err := LoadFiles([]string{writeRules(t, "groups:\n  - name: g\n  - name: g\n")}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "defined twice") {
		t.Errorf("duplicate group: %v", err)
	}
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

func TestRecordingRules(t *testing.T) {
	h := newHarness(t, `
groups:
  - name: g
    rules:
      - record: job:requests:sum
        expr: sum by (job) (requests)
        labels: {source: rule}
      - record: job:requests:doubled
        expr: job:requests:sum * 2
`, nil)
	h.set(t0, 3, "__name__", "requests", "job", "a", "i", "1")
	h.set(t0, 4, "__name__", "requests", "job", "a", "i", "2")
	h.set(t0, 5, "__name__", "requests", "job", "b", "i", "1")
	h.eval(t0)

	want := []string{`job:requests:sum{job="a", source="rule"} 7`, `job:requests:sum{job="b", source="rule"} 5`}
	if got := h.query("job:requests:sum", t0); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// The second rule sees the first rule's output at the same timestamp.
	if got := h.query("job:requests:doubled", t0); len(got) != 2 || !strings.HasSuffix(got[0], " 14") {
		t.Errorf("chained rule: %v", got)
	}
	if r := h.rule("job:requests:sum"); r.Health != HealthOK || !r.LastEvaluation.Equal(t0) {
		t.Errorf("status = %+v", r)
	}

	// Job b stops reporting: its recorded series ends at the next
	// evaluation instead of lingering through the lookback window.
	t1 := t0.Add(15 * time.Second)
	h.set(t1, 3, "__name__", "requests", "job", "a", "i", "1")
	h.set(t1, 4, "__name__", "requests", "job", "a", "i", "2")
	h.set(t1, tsdb.StaleNaN, "__name__", "requests", "job", "b", "i", "1")
	h.eval(t1)
	if got := h.query("job:requests:sum", t1); len(got) != 1 || !strings.Contains(got[0], `job="a"`) {
		t.Errorf("after b disappeared: %v", got)
	}
}

func TestRecordingRuleErrors(t *testing.T) {
	h := newHarness(t, `
groups:
  - name: g
    rules:
      - record: collapsed
        expr: requests
        labels: {i: same}
`, nil)
	h.set(t0, 1, "__name__", "requests", "i", "1")
	h.eval(t0)
	// Two series, now one label set after the rule's labels: an error, and
	// nothing stored.
	h.set(t0.Add(time.Second), 1, "__name__", "requests", "i", "2")
	h.eval(t0.Add(time.Second))
	r := h.rule("collapsed")
	if r.Health != HealthErr || !strings.Contains(r.LastError, "same labelset") {
		t.Errorf("status = %+v", r)
	}
	// A failed evaluation marks nothing stale: the last good result is
	// still there.
	if got := h.query("collapsed", t0.Add(time.Second)); len(got) != 1 {
		t.Errorf("after failure: %v", got)
	}
}

func TestAlertLifecycle(t *testing.T) {
	h := newHarness(t, `
groups:
  - name: g
    rules:
      - alert: HighErrorRate
        expr: errors > 0.05
        for: 30s
        labels: {severity: "{{ if gt $value 0.5 }}page{{ else }}ticket{{ end }}"}
        annotations:
          summary: "{{ $labels.service }} errors at {{ $value | humanizePercentage }}"
`, nil)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	h.set(at(0), 0.1, "__name__", "errors", "service", "api")
	h.eval(at(0))
	r := h.rule("HighErrorRate")
	if len(r.Alerts) != 1 || r.Alerts[0].State != StatePending || r.State() != StatePending {
		t.Fatalf("at 0s: %+v", r.Alerts)
	}
	a := r.Alerts[0]
	if a.Labels.String() != `{alertname="HighErrorRate", service="api", severity="ticket"}` || a.Annotations["summary"] != "api errors at 10%" {
		t.Errorf("alert = %s %v", a.Labels, a.Annotations)
	}
	if got := h.query(`ALERTS`, at(0)); len(got) != 1 || !strings.Contains(got[0], `alertstate="pending"`) {
		t.Errorf("ALERTS at 0s: %v", got)
	}

	h.set(at(15), 0.1, "__name__", "errors", "service", "api")
	h.eval(at(15))
	if r := h.rule("HighErrorRate"); r.Alerts[0].State != StatePending {
		t.Errorf("at 15s, for is not over: %v", r.Alerts[0].State)
	}

	h.set(at(30), 0.1, "__name__", "errors", "service", "api")
	h.eval(at(30))
	r = h.rule("HighErrorRate")
	if r.Alerts[0].State != StateFiring || !r.Alerts[0].ActiveAt.Equal(at(0)) || !r.Alerts[0].FiredAt.Equal(at(30)) {
		t.Errorf("at 30s: %+v", r.Alerts[0])
	}
	// The pending ALERTS series ends as the firing one starts.
	if got := h.query(`ALERTS`, at(30)); len(got) != 1 || !strings.Contains(got[0], `alertstate="firing"`) {
		t.Errorf("ALERTS at 30s: %v", got)
	}

	// Resolution: no active alerts, and ALERTS ends at once.
	h.set(at(45), 0.01, "__name__", "errors", "service", "api")
	h.eval(at(45))
	if r := h.rule("HighErrorRate"); len(r.Alerts) != 0 || r.State() != StateInactive {
		t.Errorf("at 45s: %+v", r.Alerts)
	}
	if got := h.query(`ALERTS`, at(45)); len(got) != 0 {
		t.Errorf("ALERTS at 45s: %v", got)
	}
}

func TestPendingAlertThatClearsNeverFires(t *testing.T) {
	h := newHarness(t, "groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: x > 1\n        for: 1m\n", nil)
	h.set(t0, 2, "__name__", "x")
	h.eval(t0)
	h.set(t0.Add(15*time.Second), 0, "__name__", "x")
	h.eval(t0.Add(15 * time.Second))
	// The condition returns: a new pending period starts from scratch.
	h.set(t0.Add(30*time.Second), 2, "__name__", "x")
	h.eval(t0.Add(30 * time.Second))
	a := h.rule("A").Alerts
	if len(a) != 1 || a[0].State != StatePending || !a[0].ActiveAt.Equal(t0.Add(30*time.Second)) {
		t.Errorf("alerts = %+v", a)
	}
}

// fakeAM records what an Alertmanager would receive.
type fakeAM struct {
	mu      sync.Mutex
	batches [][]amAlert
	got     chan struct{}
	status  int
}

func newFakeAM(t *testing.T) (*fakeAM, string) {
	f := &fakeAM{got: make(chan struct{}, 100), status: 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/alerts" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var b []amAlert
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &b)
		f.mu.Lock()
		f.batches = append(f.batches, b)
		status := f.status
		f.mu.Unlock()
		w.WriteHeader(status)
		f.got <- struct{}{}
	}))
	t.Cleanup(srv.Close)
	return f, strings.TrimPrefix(srv.URL, "http://")
}

func (f *fakeAM) wait(t *testing.T) []amAlert {
	t.Helper()
	select {
	case <-f.got:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.batches[len(f.batches)-1]
}

func (f *fakeAM) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches)
}

func TestNotifications(t *testing.T) {
	am, addr := newFakeAM(t)
	cfg, err := config.Parse([]byte("alerting:\n  alertmanagers:\n    - static_configs: [{targets: ['" + addr + "']}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	n := NewNotifier(cfg.Alerting, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := newHarness(t, "groups:\n  - name: g\n    rules:\n      - alert: Down\n        expr: up == 0\n        for: 15s\n        annotations: {summary: '{{ $labels.job }} is down'}\n", n)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	down := func(s int) { h.set(at(s), 0, "__name__", "up", "job", "db"); h.eval(at(s)) }

	down(0) // pending: nothing sent
	down(15)
	b := am.wait(t)
	if len(b) != 1 || b[0].Labels["alertname"] != "Down" || b[0].Labels["job"] != "db" || b[0].Annotations["summary"] != "db is down" {
		t.Fatalf("firing notification = %+v", b)
	}
	if !b[0].StartsAt.Equal(at(15)) || !b[0].EndsAt.Equal(at(15).Add(4*time.Minute)) {
		t.Errorf("startsAt %v endsAt %v", b[0].StartsAt, b[0].EndsAt)
	}

	// Still firing: not re-sent until resendDelay has passed.
	down(30)
	down(60)
	time.Sleep(100 * time.Millisecond)
	if c := am.count(); c != 1 {
		t.Errorf("re-sent too early: %d batches", c)
	}
	down(75)
	if b := am.wait(t); len(b) != 1 {
		t.Errorf("resend = %+v", b)
	}

	// Resolved: sent at once, with endsAt the resolution time.
	h.set(at(90), 1, "__name__", "up", "job", "db")
	h.eval(at(90))
	b = am.wait(t)
	if len(b) != 1 || !b[0].EndsAt.Equal(at(90)) {
		t.Errorf("resolved notification = %+v", b)
	}

	// The fake Alertmanager signals before the notifier sees its response,
	// so wait for the counter rather than reading it once.
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.Reset()
		h.m.WriteMetrics(&sb)
		if strings.Contains(sb.String(), "tinyobs_notifications_sent_total 3") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []string{"tinyobs_notifications_sent_total 3", `tinyobs_rule_evaluations_total{rule_group="g"} 6`, "tinyobs_notifications_errors_total 0"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("metrics missing %q:\n%s", want, sb.String())
		}
	}
}

func TestNotificationFailuresAreCounted(t *testing.T) {
	am, addr := newFakeAM(t)
	am.status = 500
	cfg, _ := config.Parse([]byte("alerting:\n  alertmanagers:\n    - static_configs: [{targets: ['" + addr + "']}]\n"))
	n := NewNotifier(cfg.Alerting, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	n.Send([]*Alert{{Labels: labels.FromStrings("alertname", "A"), State: StateFiring}})
	am.wait(t)
	var sb strings.Builder
	for i := 0; i < 50 && !strings.Contains(sb.String(), "errors_total 1"); i++ {
		time.Sleep(10 * time.Millisecond)
		sb.Reset()
		n.writeMetrics(&sb)
	}
	if !strings.Contains(sb.String(), "tinyobs_notifications_errors_total 1") {
		t.Errorf("metrics:\n%s", sb.String())
	}
}

func TestQueueIsBounded(t *testing.T) {
	n := &Notifier{wake: make(chan struct{}, 1)}
	batch := make([]*Alert, queueCapacity/2+1)
	n.Send(batch)
	n.Send(batch)
	if len(n.queue) != queueCapacity || n.dropped != 2 {
		t.Errorf("queue %d, dropped %d", len(n.queue), n.dropped)
	}
}

func TestQueryErrorsAreReported(t *testing.T) {
	h := newHarness(t, "groups:\n  - name: g\n    rules:\n      - record: r\n        expr: 'label_replace(x, \"y\", \"$1\", \"z\", \"[\")'\n", nil)
	h.set(t0, 1, "__name__", "x", "z", "a")
	h.eval(t0)
	if r := h.rule("r"); r.Health != HealthErr || r.LastError == "" {
		t.Errorf("status = %+v", r)
	}
	var sb strings.Builder
	h.m.WriteMetrics(&sb)
	if !strings.Contains(sb.String(), `tinyobs_rule_evaluation_failures_total{rule_group="g"} 1`) {
		t.Errorf("metrics:\n%s", sb.String())
	}
}

func TestRunEvaluatesOnSchedule(t *testing.T) {
	h := newHarness(t, "groups:\n  - name: g\n    interval: 50ms\n    rules:\n      - record: one\n        expr: vector(1)\n", nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.m.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for h.rule("one").Health != HealthOK {
		if time.Now().After(deadline) {
			t.Fatal("never evaluated")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Evaluation timestamps are aligned to the interval plus the group's
	// fixed offset, so they are a whole number of intervals apart.
	first := h.rule("one").LastEvaluation
	for h.rule("one").LastEvaluation.Equal(first) {
		time.Sleep(5 * time.Millisecond)
	}
	if d := h.rule("one").LastEvaluation.Sub(first); d%(50*time.Millisecond) != 0 {
		t.Errorf("evaluations %v apart", d)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestTemplateFuncs(t *testing.T) {
	for _, tc := range []struct {
		f    func(float64) string
		in   float64
		want string
	}{
		{humanize, 1234567, "1.235M"}, {humanize, 0.0012, "1.2m"}, {humanize, 0, "0"}, {humanize, 12, "12"},
		{humanize1024, 2048, "2ki"}, {humanize1024, 1, "1"},
		{humanizeDuration, 90, "1m 30s"}, {humanizeDuration, 0.25, "250ms"}, {humanizeDuration, 90061, "1d 1h 1m 1s"},
		{humanizeDuration, 0, "0s"}, {humanizeDuration, 5, "5s"},
	} {
		if got := tc.f(tc.in); got != tc.want {
			t.Errorf("f(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
	tmpl, err := parseTemplate("x", "{{ $labels.a | toUpper }} {{ $value | printf \"%.1f\" }} {{ $labels.missing }}!")
	if err != nil {
		t.Fatal(err)
	}
	if got := expand(tmpl, templateData{Labels: map[string]string{"a": "b"}, Value: 2}); got != "B 2.0 !" {
		t.Errorf("expand = %q", got)
	}
}
