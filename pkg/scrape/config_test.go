package scrape

import (
	"strings"
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`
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
	cfg, err := ParseConfig([]byte("scrape_configs:\n  - job_name: x\n    scrape_interval: 5s\n    static_configs: [{targets: ['a:1']}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if j := cfg.ScrapeConfigs[0]; time.Duration(j.ScrapeTimeout) != 5*time.Second {
		t.Errorf("timeout is capped at the interval: %s", j.ScrapeTimeout)
	}
	if _, err := ParseConfig(nil); err != nil {
		t.Errorf("empty config: %v", err)
	}
}

func TestParseConfigErrors(t *testing.T) {
	for _, tc := range []struct{ in, err string }{
		{"scrape_configs:\n  - job_name: a\n    relabel_configs: []\n", "line 3: relabel_configs is not supported by TinyObs"},
		{"rule_files: [a.yml]\n", "line 1: rule_files is not supported"},
		{"scrape_configs:\n  - static_configs: []\n", "job_name is required"},
		{"scrape_configs:\n  - job_name: a\n  - job_name: a\n", `job "a" is defined twice`},
		{"scrape_configs:\n  - job_name: a\n    scrape_interval: 10s\n    scrape_timeout: 20s\n", "greater than scrape_interval"},
		{"scrape_configs:\n  - job_name: a\n    scrape_interval: 10 seconds\n", "invalid duration"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['http://a:1/metrics']}]\n", "must be host:port"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['a:1', 'a:1']}]\n", "listed twice"},
		{"scrape_configs:\n  - job_name: a\n    static_configs: [{targets: ['a:1'], labels: {__x: y}}]\n", "invalid target label name"},
		{"scrape_configs:\n  - job_name: a\n    scheme: ftp\n", "must be http or https"},
		{"scrape_configs:\n  - job_name: a\n    metrics_path: metrics\n", "must start with /"},
	} {
		_, err := ParseConfig([]byte(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("ParseConfig(%q) error = %v, want one containing %q", tc.in, err, tc.err)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"15s": 15 * time.Second, "1m30s": 90 * time.Second, "1d": 24 * time.Hour,
		"2w": 14 * 24 * time.Hour, "500ms": 500 * time.Millisecond, "0": 0,
	} {
		got, err := ParseDuration(in)
		if err != nil || time.Duration(got) != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"1.5s", "s", "1s1m", "-1s"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) succeeded", in)
		}
	}
}
