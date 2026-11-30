package scrape

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

// Sample is one parsed exposition line.
type Sample struct {
	Labels labels.Labels // includes __name__
	V      float64
	T      int64 // milliseconds; meaningful only when HasT
	HasT   bool
}

// ParseText parses the Prometheus text exposition format, version 0.0.4:
// https://prometheus.io/docs/instrumenting/exposition_formats/#text-based-format
//
// It returns the samples in exposition order and the metadata of each metric
// family that declared a TYPE or HELP. Any malformed line fails the whole
// parse, as it does in Prometheus: a partially read scrape would store a
// subset of a target's series and stale-mark the rest.
func ParseText(b []byte) ([]Sample, map[string]tsdb.Metadata, error) {
	var out []Sample
	meta := map[string]tsdb.Metadata{}
	for n := 1; len(b) > 0; n++ {
		var line []byte
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			line, b = b, nil
		}
		line = bytes.TrimRight(line, " \t\r")
		line = bytes.TrimLeft(line, " \t")
		if len(line) == 0 {
			continue
		}
		var err error
		if line[0] == '#' {
			err = parseComment(string(line), meta)
		} else {
			var s Sample
			s, err = parseSample(string(line))
			out = append(out, s)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: %w", n, err)
		}
	}
	return out, meta, nil
}

// parseComment handles "# HELP name text" and "# TYPE name type". Other
// comments are ignored.
func parseComment(line string, meta map[string]tsdb.Metadata) error {
	f := strings.Fields(line[1:])
	if len(f) < 2 || (f[0] != "HELP" && f[0] != "TYPE") {
		return nil
	}
	name := f[1]
	if !labels.IsValidMetricName(name) {
		return fmt.Errorf("invalid metric name %q in %s", name, f[0])
	}
	md := meta[name]
	switch f[0] {
	case "TYPE":
		if len(f) != 3 {
			return fmt.Errorf("TYPE for %s needs exactly one type", name)
		}
		switch f[2] {
		case "counter", "gauge", "histogram", "summary":
			md.Type = f[2]
		case "untyped":
			md.Type = "unknown"
		default:
			return fmt.Errorf("unknown metric type %q for %s", f[2], name)
		}
	case "HELP":
		// The docstring is everything after the name, with \\ and \n escapes.
		rest := strings.TrimLeft(line[1:], " \t")
		rest = strings.TrimLeft(rest[len("HELP"):], " \t")
		rest = strings.TrimLeft(rest[len(name):], " \t")
		md.Help = unescape(rest, false)
	}
	meta[name] = md
	return nil
}

// parseSample parses `name{label="value",...} value [timestamp]`.
func parseSample(line string) (Sample, error) {
	var s Sample
	i := 0
	for i < len(line) && line[i] != '{' && line[i] != ' ' && line[i] != '\t' {
		i++
	}
	name := line[:i]
	rest := strings.TrimLeft(line[i:], " \t")
	if strings.HasPrefix(name, `"`) || strings.HasPrefix(rest, `{"`) {
		return s, fmt.Errorf("quoted (UTF-8) metric names are not supported")
	}
	if !labels.IsValidMetricName(name) {
		return s, fmt.Errorf("invalid metric name %q", name)
	}
	lb := []labels.Label{{Name: labels.MetricName, Value: name}}
	if strings.HasPrefix(rest, "{") {
		var err error
		lb, rest, err = parseLabels(rest[1:], lb)
		if err != nil {
			return s, fmt.Errorf("%s: %w", name, err)
		}
	}
	f := strings.Fields(rest)
	if len(f) < 1 || len(f) > 2 {
		return s, fmt.Errorf("%s: expected a value and an optional timestamp, got %q", name, strings.TrimSpace(rest))
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return s, fmt.Errorf("%s: invalid value %q", name, f[0])
	}
	s.V = v
	if len(f) == 2 {
		if s.T, err = strconv.ParseInt(f[1], 10, 64); err != nil {
			return s, fmt.Errorf("%s: invalid timestamp %q", name, f[1])
		}
		s.HasT = true
	}
	s.Labels = labels.New(lb...)
	for j := 1; j < len(s.Labels); j++ {
		if s.Labels[j].Name == s.Labels[j-1].Name {
			return s, fmt.Errorf("%s: duplicate label %q", name, s.Labels[j].Name)
		}
	}
	return s, nil
}

// parseLabels reads `name="value", ... }` (the opening brace already
// consumed) and returns the rest of the line. Empty values are dropped: an
// empty label is the same as an absent one.
func parseLabels(s string, lb []labels.Label) ([]labels.Label, string, error) {
	for {
		s = strings.TrimLeft(s, " \t")
		if strings.HasPrefix(s, "}") {
			return lb, s[1:], nil
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, "", fmt.Errorf("expected label name followed by =")
		}
		name := strings.TrimRight(s[:eq], " \t")
		if !labels.IsValidLabelName(name) {
			return nil, "", fmt.Errorf("invalid label name %q", name)
		}
		s = strings.TrimLeft(s[eq+1:], " \t")
		if !strings.HasPrefix(s, `"`) {
			return nil, "", fmt.Errorf("label %s: value must be quoted", name)
		}
		end, escaped := -1, false
		for j := 1; j < len(s); j++ {
			switch {
			case escaped:
				escaped = false
			case s[j] == '\\':
				escaped = true
			case s[j] == '"':
				end = j
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return nil, "", fmt.Errorf("label %s: unterminated value", name)
		}
		if v := unescape(s[1:end], true); v != "" {
			lb = append(lb, labels.Label{Name: name, Value: v})
		}
		s = strings.TrimLeft(s[end+1:], " \t")
		switch {
		case strings.HasPrefix(s, ","):
			s = s[1:]
		case strings.HasPrefix(s, "}"):
		default:
			return nil, "", fmt.Errorf("expected , or } after label %s", name)
		}
	}
}

// unescape resolves \\ and \n, and \" when quoted is set. Other backslashes
// are kept literally, as Prometheus does.
func unescape(s string, quoted bool) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch c := s[i+1]; {
		case c == '\\':
			b.WriteByte('\\')
		case c == 'n':
			b.WriteByte('\n')
		case c == '"' && quoted:
			b.WriteByte('"')
		default:
			b.WriteByte('\\')
			b.WriteByte(c)
		}
		i++
	}
	return b.String()
}
