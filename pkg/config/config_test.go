package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	cfg, err := Parse([]byte(`
global:
  scrape_interval: 30s
  evaluation_interval: 1m
scrape_configs:
  - job_name: api
    static_configs:
      - targets: [localhost:9100, "10.0.0.1:9100"]
        labels: {env: dev}
  - job_name: slow
    scrape_interval: 2m
    scrape_timeout: 1m30s
    metrics_path: /internal/metrics
    scheme: https
    honor_labels: true
    honor_timestamps: false
    sample_limit: 5000
    static_configs:
      - targets: [example.com:443]
`))
	if err != nil {
		t.Fatal(err)
	}
	api, slow := cfg.ScrapeConfigs[0], cfg.ScrapeConfigs[1]
	if time.Duration(api.ScrapeInterval) != 30*time.Second || time.Duration(api.ScrapeTimeout) != 10*time.Second {
		t.Errorf("api inherits global interval and default timeout: %s %s", api.ScrapeInterval, api.ScrapeTimeout)
	}
	if api.MetricsPath != "/metrics" || api.Scheme != "http" || !*api.HonorTimestamps {
		t.Errorf("api defaults: %+v", api)
	}
	if time.Duration(slow.ScrapeTimeout) != 90*time.Second || slow.Scheme != "https" || *slow.HonorTimestamps || !slow.HonorLabels || slow.SampleLimit != 5000 {
		t.Errorf("slow: %+v", slow)
	}
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := Parse([]byte("scrape_configs:\n  - job_name: x\n    scrape_interval: 5s\n    static_configs: [{targets: ['a:1']}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if j := cfg.ScrapeConfigs[0]; time.Duration(j.ScrapeTimeout) != 5*time.Second {
		t.Errorf("timeout is capped at the interval: %s", j.ScrapeTimeout)
	}
	if _, err := Parse(nil); err != nil {
		t.Errorf("empty config: %v", err)
	}
}

func TestParseConfigErrors(t *testing.T) {
	for _, tc := range []struct{ in, err string }{
		{"scrape_configs:\n  - job_name: a\n    relabel_configs: []\n", "line 3: relabel_configs is not supported by TinyObs"},
		{"remote_write: [{url: x}]\n", "line 1: remote_write is not supported"},
		{"alerting:\n  alertmanagers:\n    - static_configs: [{targets: ['am:9093']}]\n      alert_relabel_configs: []\n", "line 4: alert_relabel_configs is not supported"},
		{"alerting:\n  alertmanagers:\n    - api_version: v1\n      static_configs: [{targets: ['am:9093']}]\n", "only one"},
		{"alerting:\n  alertmanagers:\n    - scheme: http\n", "no targets"},
		{"rule_files: ['[']\n", "invalid pattern"},
		{"scrape_configs:\n  - static_configs: []\n", "job_name is required"},
		{"scrape_configs:\n  - job_name: a\n  - job_name: a\n", `job "a" is defined twice`},
		{"scrape_configs:\n  - job_name: a\n    scrape_interval: 10s\n    scrape_timeout: 20s\n", "greater than scrape_interval"},
		{"scrape_configs:\n  - job_name: a\n    scrape_interval: 10 seconds\n", "line 3: not a valid duration"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['http://a:1/metrics']}]\n", "must be host:port"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['a:1', 'a:1']}]\n", "listed twice"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['a:1'], labels: {__x: y}}]\n", "invalid target label name"},
		{"scrape_configs:\n  - job_name: a\n    scheme: ftp\n", "must be http or https"},
		{"scrape_configs:\n  - job_name: a\n    metrics_path: metrics\n", "must start with /"},
	} {
		_, err := Parse([]byte(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("Parse(%q) error = %v, want one containing %q", tc.in, err, tc.err)
		}
	}
}

func TestDurations(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"15s": 15 * time.Second, "1m30s": 90 * time.Second, "1d": 24 * time.Hour,
		"2w": 14 * 24 * time.Hour, "500ms": 500 * time.Millisecond, "0": 0,
	} {
		var d Duration
		if err := DecodeStrict([]byte(in), &d); err != nil || time.Duration(d) != want {
			t.Errorf("%q = %v, %v; want %v", in, d, err, want)
		}
	}
	for _, in := range []string{"1.5s", "s", "-1s", "10"} {
		var d Duration
		if err := DecodeStrict([]byte(in), &d); err == nil {
			t.Errorf("%q parsed as %v", in, d)
		}
	}
}

func TestRuleFilesAndAlerting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tinyobs.yml")
	os.WriteFile(path, []byte(`
global:
  evaluation_interval: 30s
rule_files: [rules/*.yml, /etc/abs.yml]
alerting:
  alertmanagers:
    - path_prefix: /am/
      static_configs: [{targets: ['a:9093', 'b:9093']}]
`), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "rules/*.yml"); cfg.RuleFiles[0] != want || cfg.RuleFiles[1] != "/etc/abs.yml" {
		t.Errorf("rule files = %v", cfg.RuleFiles)
	}
	if time.Duration(cfg.Global.EvaluationInterval) != 30*time.Second {
		t.Errorf("evaluation_interval = %v", cfg.Global.EvaluationInterval)
	}
	am := cfg.Alerting.Alertmanagers[0]
	if urls := am.URLs(); len(urls) != 2 || urls[0] != "http://a:9093/am/api/v2/alerts" {
		t.Errorf("urls = %v", urls)
	}
	if time.Duration(am.Timeout) != 10*time.Second {
		t.Errorf("timeout = %v", am.Timeout)
	}
	empty, _ := Parse(nil)
	if time.Duration(empty.Global.EvaluationInterval) != DefaultEvaluationInterval {
		t.Errorf("default evaluation_interval = %v", empty.Global.EvaluationInterval)
	}
}
