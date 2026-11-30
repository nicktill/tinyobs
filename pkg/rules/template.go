package rules

import (
	"fmt"
	"math"
	"strings"
	"text/template"
	"time"
)

// Alert labels and annotations are Go templates, as in Prometheus. $labels
// holds the alert's labels from the expression result, and $value its
// value:
//
//	summary: "{{ $labels.instance }} is {{ $value | humanizePercentage }} full"
//
// The functions are the subset of Prometheus's that need no query access.
// Using any other function is a load error.
const templatePreamble = "{{$labels := .Labels}}{{$value := .Value}}"

var templateFuncs = template.FuncMap{
	"humanize":           humanize,
	"humanize1024":       humanize1024,
	"humanizeDuration":   humanizeDuration,
	"humanizePercentage": func(v float64) string { return fmt.Sprintf("%.4g%%", v*100) },
	"humanizeTimestamp": func(v float64) string {
		return time.UnixMilli(int64(v * 1000)).UTC().Format("2006-01-02 15:04:05.999 -0700 MST")
	},
	"toUpper": strings.ToUpper,
	"toLower": strings.ToLower,
}

type templateData struct {
	Labels map[string]string
	Value  float64
}

func parseTemplate(name, text string) (*template.Template, error) {
	return template.New(name).Funcs(templateFuncs).Option("missingkey=zero").Parse(templatePreamble + text)
}

// expand runs t. An execution error becomes the result, as in Prometheus,
// so a broken annotation shows up where someone will read it.
func expand(t *template.Template, d templateData) string {
	var b strings.Builder
	if err := t.Execute(&b, d); err != nil {
		return fmt.Sprintf("<error expanding template: %v>", err)
	}
	return b.String()
}

func special(v float64) bool { return v == 0 || math.IsNaN(v) || math.IsInf(v, 0) }

// humanize formats v with an SI prefix: 1234567 → "1.235M", 0.0012 → "1.2m".
func humanize(v float64) string {
	if special(v) {
		return fmt.Sprintf("%.4g", v)
	}
	prefix := ""
	if math.Abs(v) >= 1 {
		for _, p := range []string{"k", "M", "G", "T", "P", "E", "Z", "Y"} {
			if math.Abs(v) < 1000 {
				break
			}
			prefix, v = p, v/1000
		}
	} else {
		for _, p := range []string{"m", "u", "n", "p", "f", "a", "z", "y"} {
			if math.Abs(v) >= 1 {
				break
			}
			prefix, v = p, v*1000
		}
	}
	return fmt.Sprintf("%.4g%s", v, prefix)
}

// humanize1024 formats v with a binary prefix: 2048 → "2ki".
func humanize1024(v float64) string {
	if math.Abs(v) <= 1 || math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Sprintf("%.4g", v)
	}
	prefix := ""
	for _, p := range []string{"ki", "Mi", "Gi", "Ti", "Pi", "Ei", "Zi", "Yi"} {
		if math.Abs(v) < 1024 {
			break
		}
		prefix, v = p, v/1024
	}
	return fmt.Sprintf("%.4g%s", v, prefix)
}

// humanizeDuration formats seconds: 90 → "1m 30s", 0.25 → "250ms".
func humanizeDuration(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Sprintf("%.4g", v)
	}
	if v == 0 {
		return "0s"
	}
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	if v >= 1 {
		s := int64(v)
		days, hours, minutes, seconds := s/86400, s/3600%24, s/60%60, s%60
		switch {
		case days != 0:
			return fmt.Sprintf("%s%dd %dh %dm %ds", sign, days, hours, minutes, seconds)
		case hours != 0:
			return fmt.Sprintf("%s%dh %dm %ds", sign, hours, minutes, seconds)
		case minutes != 0:
			return fmt.Sprintf("%s%dm %ds", sign, minutes, seconds)
		}
		return fmt.Sprintf("%s%.4gs", sign, v)
	}
	prefix := ""
	for _, p := range []string{"m", "u", "n"} {
		if v >= 1 {
			break
		}
		prefix, v = p, v*1000
	}
	return fmt.Sprintf("%s%.4g%ss", sign, v, prefix)
}
