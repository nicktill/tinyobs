package rules

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/nicktill/tinyobs/pkg/config"
	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/promql"
)

// The rule file format is Prometheus's:
// https://prometheus.io/docs/prometheus/latest/configuration/recording_rules/
// Fields TinyObs doesn't implement (limit, query_offset, keep_firing_for)
// are rejected by name.
type ruleFile struct {
	Groups []groupDef `yaml:"groups"`
}

type groupDef struct {
	Name     string          `yaml:"name"`
	Interval config.Duration `yaml:"interval"`
	Rules    []ruleDef       `yaml:"rules"`
}

type ruleDef struct {
	Record      string            `yaml:"record"`
	Alert       string            `yaml:"alert"`
	Expr        string            `yaml:"expr"`
	For         config.Duration   `yaml:"for"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
}

// LoadFiles reads every rule file matching the patterns. Groups without an
// interval use defaultInterval. Any invalid rule fails the whole load, with
// the file, group and rule named, so a typo can't silently disable an alert.
func LoadFiles(patterns []string, defaultInterval time.Duration) ([]*Group, error) {
	var files []string
	for _, p := range patterns {
		m, err := filepath.Glob(p)
		if err != nil {
			return nil, fmt.Errorf("rule_files %q: %w", p, err)
		}
		if len(m) == 0 && !strings.ContainsAny(p, "*?[") {
			return nil, fmt.Errorf("rule file %s does not exist", p)
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	var groups []*Group
	for _, f := range files {
		gs, err := loadFile(f, defaultInterval)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		groups = append(groups, gs...)
	}
	return groups, nil
}

func loadFile(path string, defaultInterval time.Duration) ([]*Group, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rf ruleFile
	if err := config.DecodeStrict(b, &rf); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []*Group
	for _, gd := range rf.Groups {
		if gd.Name == "" {
			return nil, fmt.Errorf("a group has no name")
		}
		if seen[gd.Name] {
			return nil, fmt.Errorf("group %q is defined twice", gd.Name)
		}
		seen[gd.Name] = true
		g := &Group{Name: gd.Name, File: path, Interval: time.Duration(gd.Interval)}
		if g.Interval == 0 {
			g.Interval = defaultInterval
		}
		for i, rd := range gd.Rules {
			r, err := newRule(rd)
			if err != nil {
				name := rd.Record + rd.Alert
				if name == "" {
					name = fmt.Sprintf("#%d", i+1)
				}
				return nil, fmt.Errorf("group %q, rule %s: %w", gd.Name, name, err)
			}
			g.rules = append(g.rules, r)
		}
		out = append(out, g)
	}
	return out, nil
}

func newRule(rd ruleDef) (*Rule, error) {
	r := &Rule{Expr: strings.TrimSpace(rd.Expr), For: time.Duration(rd.For), Labels: rd.Labels, Annotations: rd.Annotations}
	switch {
	case rd.Record != "" && rd.Alert != "":
		return nil, fmt.Errorf("a rule sets both record and alert")
	case rd.Record != "":
		r.Kind, r.Name = KindRecording, rd.Record
		if !labels.IsValidMetricName(r.Name) {
			return nil, fmt.Errorf("invalid metric name %q", r.Name)
		}
		if rd.For != 0 {
			return nil, fmt.Errorf("for is only valid on alerting rules")
		}
		if len(rd.Annotations) > 0 {
			return nil, fmt.Errorf("annotations are only valid on alerting rules")
		}
	case rd.Alert != "":
		r.Kind, r.Name = KindAlerting, rd.Alert
	default:
		return nil, fmt.Errorf("a rule needs record or alert")
	}
	if r.Expr == "" {
		return nil, fmt.Errorf("expr is required")
	}
	expr, err := promql.Parse(r.Expr)
	if err != nil {
		return nil, fmt.Errorf("expr: %w", err)
	}
	if t := expr.Type(); t != promql.TypeVector && t != promql.TypeScalar {
		return nil, fmt.Errorf("expr must be an instant vector or scalar, not a %s", t)
	}
	for name := range rd.Labels {
		if !labels.IsValidLabelName(name) || strings.HasPrefix(name, "__") {
			return nil, fmt.Errorf("invalid label name %q", name)
		}
	}
	for name := range rd.Annotations {
		if !labels.IsValidLabelName(name) {
			return nil, fmt.Errorf("invalid annotation name %q", name)
		}
	}
	if r.Kind == KindAlerting {
		// Label values and annotations are templates; parse them now so a
		// broken template is a load error, not a runtime surprise.
		r.labelTmpl, err = parseTemplates(r.Name, rd.Labels)
		if err != nil {
			return nil, err
		}
		r.annotationTmpl, err = parseTemplates(r.Name, rd.Annotations)
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}

func parseTemplates(rule string, m map[string]string) (map[string]*template.Template, error) {
	out := make(map[string]*template.Template, len(m))
	for k, text := range m {
		t, err := parseTemplate(rule+"."+k, text)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", k, err)
		}
		out[k] = t
	}
	return out, nil
}
