package scrape

import (
	"math"
	"strings"
	"testing"

	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

func TestParseText(t *testing.T) {
	in := `# HELP http_requests_total Requests served.\nSecond line.
# TYPE http_requests_total counter
http_requests_total{method="GET",code="200"} 1027 1395066363000
http_requests_total{method="POST", code="400",} 3
# A comment that is neither HELP nor TYPE.

msdos_file_access_time_seconds{path="C:\\DIR\\FILE.TXT",error="Cannot find file:\n\"FILE.TXT\""} 1.458255915e9
# TYPE rpc_duration_seconds histogram
rpc_duration_seconds_bucket{le="0.05"} 24054
rpc_duration_seconds_bucket{le="+Inf"} 144320
rpc_duration_seconds_sum 53423
rpc_duration_seconds_count 144320
empty_label{a="",b="x"} 1
special{v="nan"} NaN
special{v="inf"} +Inf
special{v="-inf"} -Inf
spaced {a="b"}	7
# TYPE something_old untyped
something_old 0
`
	samples, meta, err := ParseText([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		lset string
		v    float64
		t    int64
	}{
		{`http_requests_total{code="200", method="GET"}`, 1027, 1395066363000},
		{`http_requests_total{code="400", method="POST"}`, 3, 0},
		{`msdos_file_access_time_seconds{error="Cannot find file:\n\"FILE.TXT\"", path="C:\\DIR\\FILE.TXT"}`, 1.458255915e9, 0},
		{`rpc_duration_seconds_bucket{le="0.05"}`, 24054, 0},
		{`rpc_duration_seconds_bucket{le="+Inf"}`, 144320, 0},
		{`rpc_duration_seconds_sum{}`, 53423, 0},
		{`rpc_duration_seconds_count{}`, 144320, 0},
		{`empty_label{b="x"}`, 1, 0},
		{`special{v="nan"}`, math.NaN(), 0},
		{`special{v="inf"}`, math.Inf(1), 0},
		{`special{v="-inf"}`, math.Inf(-1), 0},
		{`spaced{a="b"}`, 7, 0},
		{`something_old{}`, 0, 0},
	}
	if len(samples) != len(want) {
		t.Fatalf("got %d samples, want %d: %v", len(samples), len(want), samples)
	}
	for i, w := range want {
		s := samples[i]
		if s.Labels.String() != w.lset {
			t.Errorf("sample %d: labels %s, want %s", i, s.Labels, w.lset)
		}
		if s.V != w.v && !(math.IsNaN(w.v) && math.IsNaN(s.V)) {
			t.Errorf("sample %d: value %v, want %v", i, s.V, w.v)
		}
		if s.HasT != (w.t != 0) || s.T != w.t {
			t.Errorf("sample %d: timestamp %d (%v), want %d", i, s.T, s.HasT, w.t)
		}
		if tsdb.IsStaleNaN(s.V) {
			t.Errorf("sample %d: a scraped NaN must not be the staleness marker", i)
		}
	}
	wantMeta := map[string]tsdb.Metadata{
		"http_requests_total":  {Type: "counter", Help: "Requests served.\nSecond line."},
		"rpc_duration_seconds": {Type: "histogram"},
		"something_old":        {Type: "unknown"},
	}
	if len(meta) != len(wantMeta) {
		t.Errorf("metadata: %v", meta)
	}
	for k, v := range wantMeta {
		if meta[k] != v {
			t.Errorf("metadata %s = %+v, want %+v", k, meta[k], v)
		}
	}
}

func TestParseTextErrors(t *testing.T) {
	for _, tc := range []struct{ in, err string }{
		{"1metric 1", "invalid metric name"},
		{`m{a="b} 1`, "unterminated value"},
		{`m{a=b} 1`, "must be quoted"},
		{`m{a="b" c="d"} 1`, "expected , or }"},
		{`m{a="1",a="2"} 1`, "duplicate label"},
		{`m{0a="1"} 1`, "invalid label name"},
		{"m", "expected a value"},
		{"m one", "invalid value"},
		{"m 1 2 3", "expected a value"},
		{"m 1 soon", "invalid timestamp"},
		{"# TYPE m sideways", "unknown metric type"},
		{`{"my.metric"} 1`, "quoted (UTF-8) metric names"},
		{"ok 1\nbad{ 1", "line 2"},
	} {
		_, _, err := ParseText([]byte(tc.in))
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("ParseText(%q) error = %v, want one containing %q", tc.in, err, tc.err)
		}
	}
}

func TestParsedLabelsAreValidSeries(t *testing.T) {
	samples, _, err := ParseText([]byte(`a_metric{z="1",b="2",m="3"} 1`))
	if err != nil {
		t.Fatal(err)
	}
	if err := labels.Validate(samples[0].Labels); err != nil {
		t.Fatal(err)
	}
}
