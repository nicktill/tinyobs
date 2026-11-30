package scrape

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nicktill/tinyobs/pkg/labels"
)

// Config is the subset of prometheus.yml that TinyObs implements: global
// scrape settings and scrape_configs with static_configs.
//
// Settings TinyObs does not implement are rejected rather than ignored. A
// relabel_configs block that was silently skipped, for example, would store
// different series than Prometheus would from the same file.
type Config struct {
	Global        GlobalConfig `yaml:"global"`
	ScrapeConfigs []*JobConfig `yaml:"scrape_configs"`
}

// GlobalConfig holds defaults for every job.
type GlobalConfig struct {
	ScrapeInterval Duration `yaml:"scrape_interval"`
	ScrapeTimeout  Duration `yaml:"scrape_timeout"`
	// EvaluationInterval is accepted so that existing prometheus.yml files
	// load. TinyObs has no rules, so it has no effect.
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

// Defaults. Prometheus's built-in scrape interval is one minute; TinyObs uses
// the 15 seconds that Prometheus's example configuration sets, because the
// dashboard is meant to show what an application is doing right now.
const (
	DefaultScrapeInterval = 15 * time.Second
	DefaultScrapeTimeout  = 10 * time.Second
)

// LoadConfig reads and validates a configuration file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// ParseConfig parses and validates a configuration, filling in defaults.
func ParseConfig(b []byte) (*Config, error) {
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, unsupported(err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

var unknownField = regexp.MustCompile(`line (\d+): field (\S+) not found in type \S+`)

// unsupported rewords yaml.v3's unknown-field errors, which is how a
// Prometheus feature TinyObs lacks (relabel_configs, rule_files, ...) shows up.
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
		g.ScrapeTimeout = Duration(min(DefaultScrapeTimeout, time.Duration(g.ScrapeInterval)))
	}
	if g.ScrapeTimeout > g.ScrapeInterval {
		return fmt.Errorf("global: scrape_timeout %s is greater than scrape_interval %s", g.ScrapeTimeout, g.ScrapeInterval)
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
	switch j.Scheme {
	case "":
		j.Scheme = "http"
	case "http", "https":
	default:
		return fmt.Errorf("scheme %q must be http or https", j.Scheme)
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
			if _, _, err := net.SplitHostPort(t); err != nil || strings.Contains(t, "/") {
				return fmt.Errorf("target %q must be host:port", t)
			}
			if targets[t] {
				return fmt.Errorf("target %q is listed twice", t)
			}
			targets[t] = true
		}
	}
	return nil
}

// Duration is a Prometheus duration: a sequence of numbers with the units
// y, w, d, h, m, s or ms, largest first, such as "1h30m" or "15s".
type Duration time.Duration

var durationRE = regexp.MustCompile(`^(?:(\d+)y)?(?:(\d+)w)?(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?(?:(\d+)ms)?$`)

// ParseDuration parses a Prometheus duration string.
func ParseDuration(s string) (Duration, error) {
	m := durationRE.FindStringSubmatch(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	if m == nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	units := []time.Duration{365 * 24 * time.Hour, 7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second, time.Millisecond}
	var d time.Duration
	for i, u := range units {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		d += time.Duration(n) * u
	}
	return Duration(d), nil
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

func (d Duration) String() string { return time.Duration(d).String() }
