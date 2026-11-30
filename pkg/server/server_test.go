package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nicktill/tinyobs/pkg/config"
	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/sdk"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func startServer(t *testing.T, dir string) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	return startServerWith(t, Config{DataDir: dir})
}

func startServerWith(t *testing.T, cfg Config) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	if cfg.Listen == "" {
		cfg.Listen = freeAddr(t)
	}
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	base := "http://" + cfg.Listen
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(base + "/-/ready"); err == nil {
			resp.Body.Close()
			return base, cancel, done
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not become ready")
	return "", nil, nil
}

func promQuery(t *testing.T, base, q string) []map[string]any {
	t.Helper()
	resp, err := http.Get(base + "/api/v1/query?" + url.Values{"query": {q}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []map[string]any `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Status != "success" {
		t.Fatalf("query %q: %v %s", q, err, body.Error)
	}
	return body.Data.Result
}

// TestEndToEnd sends metrics with the Go SDK, queries them through the
// Prometheus API, restarts the server and queries again.
func TestEndToEnd(t *testing.T) {
	dir := t.TempDir()
	base, stop, done := startServer(t, dir)

	client, err := sdk.New(sdk.ClientConfig{Service: "e2e", Endpoint: base + "/v1/ingest", FlushEvery: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	client.Start(context.Background())
	requests := client.Counter("e2e_requests_total")
	for i := 0; i < 250; i++ {
		requests.Inc("route", "/a")
		if i%5 == 0 {
			requests.Inc("route", "/b")
		}
	}
	client.Gauge("e2e_queue_depth").Set(7)
	client.Stop()

	var res []map[string]any
	for i := 0; i < 50; i++ { // the SDK sends asynchronously
		res = promQuery(t, base, `sum by (route) (e2e_requests_total)`)
		if len(res) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := map[string]string{}
	for _, r := range res {
		got[r["metric"].(map[string]any)["route"].(string)] = r["value"].([]any)[1].(string)
	}
	if got["/a"] != "250" || got["/b"] != "50" {
		t.Fatalf("counters after ingest = %v", got)
	}
	if r := promQuery(t, base, `e2e_queue_depth`); len(r) != 1 || r[0]["value"].([]any)[1] != "7" {
		t.Fatalf("gauge = %v", r)
	}

	// The V1 query endpoints are gone; the dashboard uses the Prometheus API.
	resp, err := http.Get(base + "/v1/query/range?metric=e2e_requests_total")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("V1 range endpoint: status %d, want 404", resp.StatusCode)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	base, stop, done = startServer(t, dir)
	defer func() { stop(); <-done }()
	if r := promQuery(t, base, `sum(e2e_requests_total)`); len(r) != 1 || r[0]["value"].([]any)[1] != "300" {
		t.Fatalf("after restart = %v", r)
	}
	resp, err = http.Get(base + "/api/v1/metadata?metric=e2e_requests_total")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"type":"counter"`) {
		t.Fatalf("metadata after restart: %s", b)
	}
}

func TestSelfMetrics(t *testing.T) {
	base, cancel, done := startServer(t, t.TempDir())
	defer func() { cancel(); <-done }()
	resp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		"tinyobs_series 0", `tinyobs_samples_rejected_total{reason="series_limit"} 0`, "tinyobs_series_per_metric_limit 10000",
		`tinyobs_http_request_duration_seconds_bucket{handler="/-/ready",le="+Inf"}`, `tinyobs_http_requests_total{code="200",handler="/-/ready"}`,
		"tinyobs_retention_failures_total 0",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestAuthToken(t *testing.T) {
	srv, err := New(Config{DataDir: t.TempDir(), AuthToken: "s3cret", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DB().Close()
	h := srv.Handler()
	do := func(method, path, token string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"metrics":[]}`))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, path := range []string{"/v1/ingest", "/api/v1/write"} {
		if c := do("POST", path, ""); c != http.StatusUnauthorized {
			t.Errorf("%s without token: %d", path, c)
		}
		if c := do("POST", path, "wrong"); c != http.StatusUnauthorized {
			t.Errorf("%s with wrong token: %d", path, c)
		}
	}
	if c := do("POST", "/v1/ingest", "s3cret"); c != http.StatusOK {
		t.Errorf("ingest with token: %d", c)
	}
	if c := do("GET", "/api/v1/query?query=up", ""); c != http.StatusOK {
		t.Errorf("reads should stay open: %d", c)
	}
}

// TestSelfScrape runs TinyObs scraping its own /metrics, the way Prometheus's
// default configuration does: its health becomes queryable with PromQL, and a
// clean shutdown does not leave it looking down.
func TestSelfScrape(t *testing.T) {
	dir, addr := t.TempDir(), freeAddr(t)
	sc, err := config.Parse([]byte("scrape_configs:\n  - job_name: tinyobs\n    scrape_interval: 100ms\n    static_configs: [{targets: ['" + addr + "']}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	base, stop, done := startServerWith(t, Config{Listen: addr, DataDir: dir, File: sc})

	var res []map[string]any
	for i := 0; i < 100 && len(res) == 0; i++ {
		res = promQuery(t, base, `tinyobs_http_requests_total{job="tinyobs", handler="/metrics", code="200"} > 0`)
		time.Sleep(20 * time.Millisecond)
	}
	if len(res) != 1 {
		t.Fatalf("TinyObs did not scrape its own request metrics: %v", res)
	}
	if r := promQuery(t, base, `up{job="tinyobs"}`); len(r) != 1 || r[0]["value"].([]any)[1] != "1" {
		t.Fatalf("up = %v", r)
	}
	resp, err := http.Get(base + "/api/v1/targets")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"health":"up"`) || !strings.Contains(string(b), `"scrapePool":"tinyobs"`) {
		t.Fatalf("targets: %s", b)
	}

	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	db, err := tsdb.Open(tsdb.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	series, err := db.Select(context.Background(), 0, time.Now().UnixMilli(), 0,
		labels.MustNewMatcher(labels.MatchEqual, "__name__", "up"))
	if err != nil || len(series) != 1 {
		t.Fatalf("up series: %v %v", series, err)
	}
	for _, smp := range series[0].Samples {
		if smp.V != 1 {
			t.Fatalf("up was recorded as %v; shutdown must not record the target as down", smp.V)
		}
	}
}

// The dashboard is compiled in: it is served without a web directory on
// disk, and loads nothing from a CDN.
func TestEmbeddedDashboard(t *testing.T) {
	base, cancel, done := startServer(t, t.TempDir())
	defer func() { cancel(); <-done }()
	for path, want := range map[string]string{
		"/":                                  "<title>",
		"/web/dashboard.js":                  "function",
		"/web/vendor/chart-4.4.0.umd.min.js": "Chart.js v4.4.0",
		"/web/fonts/inter-latin-400-normal.woff2": "",
	} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), want) {
			t.Errorf("%s: status %d, %d bytes", path, resp.StatusCode, len(b))
		}
		if path == "/" && strings.Contains(string(b), "cdn.") {
			t.Errorf("dashboard still loads from a CDN")
		}
	}
}

// TestAlerting runs a rule file end to end: the alert fires, is visible in
// the API, and reaches an Alertmanager.
func TestAlerting(t *testing.T) {
	received := make(chan string, 10)
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		received <- r.URL.Path + " " + string(b)
	}))
	defer am.Close()

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "rules.yml"), []byte(`
groups:
  - name: demo
    interval: 100ms
    rules:
      - record: answer
        expr: vector(42)
      - alert: AnswerIsSet
        expr: answer > 0
        annotations: {summary: "answer is {{ $value }}"}
`), 0o644)
	os.WriteFile(filepath.Join(dir, "tinyobs.yml"), []byte("rule_files: [rules.yml]\nalerting:\n  alertmanagers:\n    - static_configs: [{targets: ['"+strings.TrimPrefix(am.URL, "http://")+"']}]\n"), 0o644)
	f, err := config.Load(filepath.Join(dir, "tinyobs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	base, stop, done := startServerWith(t, Config{DataDir: t.TempDir(), File: f})
	defer func() { stop(); <-done }()

	select {
	case got := <-received:
		if !strings.HasPrefix(got, "/api/v2/alerts ") || !strings.Contains(got, `"alertname":"AnswerIsSet"`) || !strings.Contains(got, `"summary":"answer is 42"`) {
			t.Fatalf("Alertmanager received %s", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no alert reached Alertmanager")
	}
	if r := promQuery(t, base, `ALERTS{alertname="AnswerIsSet", alertstate="firing"}`); len(r) != 1 {
		t.Errorf("ALERTS = %v", r)
	}
	for path, want := range map[string]string{
		"/api/v1/alerts": `"state":"firing"`,
		"/api/v1/rules":  `"name":"answer"`,
		"/metrics":       `tinyobs_rule_evaluations_total{rule_group="demo"}`,
	} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(b), want) {
			t.Errorf("%s: missing %s in %s", path, want, b)
		}
	}
}

func TestInvalidRuleFileStopsStartup(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "rules.yml"), []byte("groups:\n  - name: g\n    rules:\n      - alert: A\n        expr: 'sum(('\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "tinyobs.yml"), []byte("rule_files: [rules.yml]\n"), 0o644)
	f, err := config.Load(filepath.Join(dir, "tinyobs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{DataDir: t.TempDir(), File: f, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err == nil || !strings.Contains(err.Error(), `rule A`) {
		t.Fatalf("New = %v, want an error naming the rule", err)
	}
}

// The shipped tinyobs.yml and rules.yml must load: they are what
// `make server` and docker-compose run.
func TestShippedConfigLoads(t *testing.T) {
	f, err := config.Load("../../tinyobs.yml")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{DataDir: t.TempDir(), File: f, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.DB().Close()
	if n := len(srv.Rules()); n != 2 {
		t.Errorf("rule groups = %d, want 2", n)
	}
	if n := len(srv.Targets()); n != 1 {
		t.Errorf("targets = %d, want 1", n)
	}
}
