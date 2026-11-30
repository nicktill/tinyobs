// Package config loads TinyObs's configuration file: the subset of
// prometheus.yml that TinyObs implements.
//
//   - global: scrape_interval, scrape_timeout, evaluation_interval.
//   - scrape_configs with static_configs (see package scrape).
//   - rule_files: recording and alerting rules (see package rules).
//   - alerting.alertmanagers with static_configs.
//
// Settings TinyObs does not implement are rejected rather than ignored. A
// relabel_configs block that was silently skipped, for example, would store
// different series than Prometheus would from the same file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/promql"
)

// Config is a parsed and validated configuration file.
type Config struct {
	Global        GlobalConfig   `yaml:"global"`
	ScrapeConfigs []*JobConfig   `yaml:"scrape_configs"`
	RuleFiles     []string       `yaml:"rule_files"`
	Alerting      AlertingConfig `yaml:"alerting"`
}

// GlobalConfig holds defaults for every job and rule group.
type GlobalConfig struct {
	ScrapeInterval     Duration `yaml:"scrape_interval"`
	ScrapeTimeout      Duration `yaml:"scrape_timeout"`
	EvaluationInterval Duration `yaml:"evaluation_interval"`
}

// JobConfig is one scrape_configs entry.
type JobConfig struct {
	JobName         string         `yaml:"job_name"`
	ScrapeInterval  Duration       `yaml:"scrape_interval"`
	ScrapeTimeout   Duration       `yaml:"scrape_timeout"`
	MetricsPath     string         `yaml:"metrics_path"`
	Scheme          string         `yaml:"scheme"`
	HonorLabels     bool           `yaml:"honor_labels"`
	HonorTimestamps *bool          `yaml:"honor_timestamps"`
	SampleLimit     int            `yaml:"sample_limit"`
	StaticConfigs   []StaticConfig `yaml:"static_configs"`
}

// StaticConfig is a list of targets sharing a set of labels.
type StaticConfig struct {
	Targets []string          `yaml:"targets"`
	Labels  map[string]string `yaml:"labels"`
}

// AlertingConfig says where firing alerts are sent.
type AlertingConfig struct {
	Alertmanagers []*AlertmanagerConfig `yaml:"alertmanagers"`
}

// AlertmanagerConfig is one alerting.alertmanagers entry. Alerts are posted
// to <scheme>://<target><path_prefix>/api/v2/alerts.
type AlertmanagerConfig struct {
	Scheme        string   `yaml:"scheme"`
	PathPrefix    string   `yaml:"path_prefix"`
	Timeout       Duration `yaml:"timeout"`
	APIVersion    string   `yaml:"api_version"`
	StaticConfigs []struct {
		Targets []string `yaml:"targets"`
	} `yaml:"static_configs"`
}

// URLs returns the alerts endpoint of every target.
func (a *AlertmanagerConfig) URLs() []string {
	var out []string
	for _, sc := range a.StaticConfigs {
		for _, t := range sc.Targets {
			out = append(out, a.Scheme+"://"+t+strings.TrimSuffix(a.PathPrefix, "/")+"/api/v2/alerts")
		}
	}
	return out
}

// Defaults. Prometheus's built-in scrape and evaluation intervals are one
// minute; TinyObs uses the 15 seconds that Prometheus's example configuration
// sets, because the dashboard is meant to show what an application is doing
// right now.
const (
	DefaultScrapeInterval      = 15 * time.Second
	DefaultScrapeTimeout       = 10 * time.Second
	DefaultEvaluationInterval  = 15 * time.Second
	DefaultAlertmanagerTimeout = 10 * time.Second
)

// Load reads and validates a configuration file. Relative rule_files are
// resolved against the file's directory, as Prometheus does.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, f := range cfg.RuleFiles {
		if !filepath.IsAbs(f) {
			cfg.RuleFiles[i] = filepath.Join(filepath.Dir(path), f)
		}
	}
	return cfg, nil
}

// Parse parses and validates a configuration, filling in defaults.
func Parse(b []byte) (*Config, error) {
	cfg := &Config{}
	if err := DecodeStrict(b, cfg); err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DecodeStrict decodes YAML into v, rejecting fields v doesn't define. An
// empty document leaves v unchanged.
func DecodeStrict(b []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return unsupported(err)
	}
	return nil
}

var unknownField = regexp.MustCompile(`line (\d+): field (\S+) not found in type \S+`)

// unsupported rewords yaml.v3's unknown-field errors, which is how a
// Prometheus feature TinyObs lacks (relabel_configs, remote_write, ...) shows
// up.
func unsupported(err error) error {
	m := unknownField.FindAllStringSubmatch(err.Error(), -1)
	if m == nil {
		return err
	}
	msgs := make([]string, len(m))
	for i, x := range m {
		msgs[i] = fmt.Sprintf("line %s: %s is not supported by TinyObs", x[1], x[2])
	}
	return errors.New(strings.Join(msgs, "; "))
}

func (c *Config) validate() error {
	g := &c.Global
	if g.ScrapeInterval == 0 {
		g.ScrapeInterval = Duration(DefaultScrapeInterval)
	}
	if g.ScrapeTimeout == 0 {
		g.ScrapeTimeout = min(Duration(DefaultScrapeTimeout), g.ScrapeInterval)
	}
	if g.ScrapeTimeout > g.ScrapeInterval {
		return fmt.Errorf("global: scrape_timeout %s is greater than scrape_interval %s", g.ScrapeTimeout, g.ScrapeInterval)
	}
	if g.EvaluationInterval == 0 {
		g.EvaluationInterval = Duration(DefaultEvaluationInterval)
	}
	seen := map[string]bool{}
	for i, j := range c.ScrapeConfigs {
		if j == nil {
			return fmt.Errorf("scrape_configs[%d] is empty", i)
		}
		if err := j.validate(g); err != nil {
			return fmt.Errorf("job %q: %w", j.JobName, err)
		}
		if seen[j.JobName] {
			return fmt.Errorf("job %q is defined twice", j.JobName)
		}
		seen[j.JobName] = true
	}
	for _, f := range c.RuleFiles {
		if _, err := filepath.Match(f, ""); err != nil {
			return fmt.Errorf("rule_files: invalid pattern %q", f)
		}
	}
	for i, am := range c.Alerting.Alertmanagers {
		if am == nil {
			return fmt.Errorf("alerting.alertmanagers[%d] is empty", i)
		}
		if err := am.validate(); err != nil {
			return fmt.Errorf("alerting.alertmanagers[%d]: %w", i, err)
		}
	}
	return nil
}

func (j *JobConfig) validate(g *GlobalConfig) error {
	if j.JobName == "" {
		return errors.New("job_name is required")
	}
	if j.ScrapeInterval == 0 {
		j.ScrapeInterval = g.ScrapeInterval
	}
	if j.ScrapeTimeout == 0 {
		j.ScrapeTimeout = min(g.ScrapeTimeout, j.ScrapeInterval)
	}
	if j.ScrapeTimeout > j.ScrapeInterval {
		return fmt.Errorf("scrape_timeout %s is greater than scrape_interval %s", j.ScrapeTimeout, j.ScrapeInterval)
	}
	if j.MetricsPath == "" {
		j.MetricsPath = "/metrics"
	}
	if !strings.HasPrefix(j.MetricsPath, "/") {
		return fmt.Errorf("metrics_path %q must start with /", j.MetricsPath)
	}
	if err := checkScheme(&j.Scheme); err != nil {
		return err
	}
	if j.HonorTimestamps == nil {
		t := true
		j.HonorTimestamps = &t
	}
	if j.SampleLimit < 0 {
		return fmt.Errorf("sample_limit must not be negative")
	}
	targets := map[string]bool{}
	for _, sc := range j.StaticConfigs {
		for name, v := range sc.Labels {
			if !labels.IsValidLabelName(name) || strings.HasPrefix(name, "__") {
				return fmt.Errorf("invalid target label name %q", name)
			}
			if v == "" {
				return fmt.Errorf("target label %q has an empty value", name)
			}
		}
		for _, t := range sc.Targets {
			if err := checkHostPort(t); err != nil {
				return err
			}
			if targets[t] {
				return fmt.Errorf("target %q is listed twice", t)
			}
			targets[t] = true
		}
	}
	return nil
}

func (a *AlertmanagerConfig) validate() error {
	if err := checkScheme(&a.Scheme); err != nil {
		return err
	}
	switch a.APIVersion {
	case "", "v2":
		a.APIVersion = "v2"
	default:
		return fmt.Errorf("api_version %q is not supported; Alertmanager's v2 API is the only one", a.APIVersion)
	}
	if a.PathPrefix != "" && !strings.HasPrefix(a.PathPrefix, "/") {
		return fmt.Errorf("path_prefix %q must start with /", a.PathPrefix)
	}
	if a.Timeout == 0 {
		a.Timeout = Duration(DefaultAlertmanagerTimeout)
	}
	if len(a.URLs()) == 0 {
		return errors.New("no targets in static_configs")
	}
	for _, sc := range a.StaticConfigs {
		for _, t := range sc.Targets {
			if err := checkHostPort(t); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkScheme(s *string) error {
	switch *s {
	case "":
		*s = "http"
	case "http", "https":
	default:
		return fmt.Errorf("scheme %q must be http or https", *s)
	}
	return nil
}

func checkHostPort(t string) error {
	if _, _, err := net.SplitHostPort(t); err != nil || strings.Contains(t, "/") {
		return fmt.Errorf("target %q must be host:port", t)
	}
	return nil
}

// Duration is a Prometheus duration, such as "1h30m", "15s" or "1d".
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Value == "0" {
		*d = 0
		return nil
	}
	v, err := promql.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) String() string { return time.Duration(d).String() }
