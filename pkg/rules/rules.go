// Package rules evaluates Prometheus recording and alerting rules.
//
// Each group runs on its own interval. Its rules are evaluated in order at
// the same timestamp, and each rule's output is committed before the next
// runs, so a rule may use the series a recording rule above it produced.
//
//   - A recording rule stores its result under the record name, with the
//     rule's labels applied.
//   - An alerting rule tracks one alert per result series: pending while the
//     condition has held for less than `for`, then firing. It stores
//     ALERTS{alertname, alertstate, ...} so alert history is queryable, and
//     firing and resolved alerts go to Alertmanager.
//
// Series a rule produced at the previous evaluation but not this one get
// staleness markers, so recorded series and ALERTS end at once. A failed
// evaluation writes nothing and marks nothing stale, as in Prometheus.
//
// Alert state lives in memory: after a restart, a pending alert starts its
// `for` period again.
package rules

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"text/template"
	"time"

	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/promql"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

// Engine evaluates instant queries. *promql.Engine implements it.
type Engine interface {
	Instant(ctx context.Context, q string, ts time.Time) (promql.Value, error)
}

// Kinds of rule.
const (
	KindRecording = "recording"
	KindAlerting  = "alerting"
)

// Rule health, as in Prometheus's /api/v1/rules.
const (
	HealthUnknown = "unknown"
	HealthOK      = "ok"
	HealthErr     = "err"
)

// Alert states.
type AlertState string

const (
	StateInactive AlertState = "inactive"
	StatePending  AlertState = "pending"
	StateFiring   AlertState = "firing"
)

const (
	// resendDelay is how often a still-firing alert is re-sent to
	// Alertmanager, which expires alerts it stops hearing about.
	resendDelay = time.Minute
	// resolvedRetention is how long a resolved alert is kept, and re-sent,
	// so Alertmanager learns it resolved even if one notification is lost.
	resolvedRetention = 15 * time.Minute
)

// Group is a set of rules evaluated together.
type Group struct {
	Name     string
	File     string
	Interval time.Duration

	rules []*Rule

	mu           sync.Mutex
	lastEval     time.Time
	evalDuration time.Duration
	evaluations  uint64
	failures     uint64
	missed       uint64
}

// Rule is a recording or alerting rule and its evaluation state.
type Rule struct {
	Kind        string
	Name        string
	Expr        string
	For         time.Duration
	Labels      map[string]string
	Annotations map[string]string

	labelTmpl      map[string]*template.Template
	annotationTmpl map[string]*template.Template

	// prev holds the series written at the previous evaluation, by Labels.Key,
	// for staleness markers. Only the group's goroutine touches it.
	prev map[string]labels.Labels

	mu           sync.Mutex
	health       string
	lastError    string
	lastEval     time.Time
	evalDuration time.Duration
	alerts       map[string]*Alert // alerting rules, by Labels.Key
}

// Alert is one series of an alerting rule's result.
type Alert struct {
	Labels      labels.Labels // includes alertname
	Annotations map[string]string
	State       AlertState
	Value       float64
	ActiveAt    time.Time
	FiredAt     time.Time
	ResolvedAt  time.Time
	LastSentAt  time.Time
	ValidUntil  time.Time
}

// Manager runs every rule group.
type Manager struct {
	db       *tsdb.DB
	engine   Engine
	notifier *Notifier // nil when no Alertmanager is configured
	groups   []*Group
	log      *slog.Logger
	now      func() time.Time
}

// NewManager returns a manager for groups. notifier may be nil.
func NewManager(db *tsdb.DB, engine Engine, groups []*Group, notifier *Notifier, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	for _, g := range groups {
		for _, r := range g.rules {
			r.health = HealthUnknown
			r.alerts = map[string]*Alert{}
		}
	}
	return &Manager{db: db, engine: engine, notifier: notifier, groups: groups, log: log, now: time.Now}
}

// Groups returns the groups, for status reporting.
func (m *Manager) Groups() []*Group { return m.groups }

// Run evaluates every group on its interval until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if m.notifier != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.notifier.Run(ctx)
		}()
	}
	for _, g := range m.groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.runGroup(ctx, g)
		}()
	}
	wg.Wait()
}

// runGroup evaluates g at interval-aligned timestamps. Each group gets a
// fixed offset within the interval, derived from its name, so groups don't
// all evaluate at once and each keeps the same phase across restarts.
func (m *Manager) runGroup(ctx context.Context, g *Group) {
	h := fnv.New64a()
	h.Write([]byte(g.File + "\xff" + g.Name))
	offset := time.Duration(h.Sum64() % uint64(g.Interval))
	now := m.now()
	next := now.Truncate(g.Interval).Add(offset)
	if next.Before(now) {
		next = next.Add(g.Interval)
	}
	for {
		t := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		m.EvalGroup(ctx, g, next)
		next = next.Add(g.Interval)
		// If evaluation overran, skip the slots that already passed rather
		// than evaluating back to back to catch up.
		if behind := m.now().Sub(next); behind > 0 {
			skip := behind/g.Interval + 1
			next = next.Add(skip * g.Interval)
			g.mu.Lock()
			g.missed += uint64(skip)
			g.mu.Unlock()
		}
	}
}

// EvalGroup evaluates every rule in g at ts, then notifies Alertmanager.
func (m *Manager) EvalGroup(ctx context.Context, g *Group, ts time.Time) {
	start := time.Now()
	failed := 0
	for _, r := range g.rules {
		if ctx.Err() != nil {
			return
		}
		if err := m.evalRule(ctx, g, r, ts); err != nil {
			failed++
		}
	}
	if ctx.Err() != nil {
		return
	}
	g.mu.Lock()
	g.lastEval, g.evalDuration = ts, time.Since(start)
	g.evaluations += uint64(len(g.rules))
	g.failures += uint64(failed)
	g.mu.Unlock()

	if m.notifier != nil {
		var out []*Alert
		for _, r := range g.rules {
			out = append(out, r.alertsToSend(ts, g.Interval)...)
		}
		if len(out) > 0 {
			m.notifier.Send(out)
		}
	}
}

func (m *Manager) evalRule(ctx context.Context, g *Group, r *Rule, ts time.Time) (err error) {
	start := time.Now()
	defer func() {
		if ctx.Err() != nil {
			return // shutting down; this evaluation says nothing about the rule
		}
		r.mu.Lock()
		prev := r.lastError
		r.lastEval, r.evalDuration = ts, time.Since(start)
		r.health, r.lastError = HealthOK, ""
		if err != nil {
			r.health, r.lastError = HealthErr, err.Error()
		}
		r.mu.Unlock()
		// Log transitions, not every evaluation: a broken rule would
		// otherwise repeat the same line every interval. The failure count
		// is in tinyobs_rule_evaluation_failures_total.
		switch {
		case err != nil && err.Error() != prev:
			m.log.Warn("rule evaluation failing", "group", g.Name, "rule", r.Name, "err", err)
		case err == nil && prev != "":
			m.log.Info("rule evaluation recovered", "group", g.Name, "rule", r.Name)
		}
	}()

	vec, err := m.query(ctx, r.Expr, ts)
	if err != nil {
		return err
	}
	var out []tsdb.Series
	switch r.Kind {
	case KindRecording:
		out, err = r.record(vec)
	case KindAlerting:
		out, err = r.updateAlerts(vec, ts)
	}
	if err != nil {
		return err
	}

	t := ts.UnixMilli()
	app := m.db.Appender()
	cur := make(map[string]labels.Labels, len(out))
	for _, s := range out {
		cur[s.Labels.Key()] = s.Labels
		app.Append(s.Labels, t, s.Samples[0].V)
	}
	for k, lset := range r.prev {
		if _, ok := cur[k]; !ok {
			app.Append(lset, t, tsdb.StaleNaN)
		}
	}
	r.prev = cur
	res, err := app.Commit()
	if err != nil {
		return fmt.Errorf("storing results: %w", err)
	}
	if res.NumRejected() > 0 {
		return fmt.Errorf("storage rejected %d samples: %v", res.NumRejected(), res.FirstError)
	}
	return nil
}

// query runs expr at ts. A scalar result becomes a one-sample vector with no
// labels, as in Prometheus.
func (m *Manager) query(ctx context.Context, expr string, ts time.Time) (promql.Vector, error) {
	v, err := m.engine.Instant(ctx, expr, ts)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case promql.Vector:
		return x, nil
	case promql.Scalar:
		return promql.Vector{{Metric: labels.Labels{}, T: x.T, F: x.V}}, nil
	}
	return nil, fmt.Errorf("rule result is a %T, not a vector or scalar", v)
}

var errDuplicate = errors.New("vector contains metrics with the same labelset after applying rule labels")

// record names and labels a recording rule's result.
func (r *Rule) record(vec promql.Vector) ([]tsdb.Series, error) {
	out := make([]tsdb.Series, 0, len(vec))
	seen := make(map[string]bool, len(vec))
	for _, s := range vec {
		lset := s.Metric.Set(labels.MetricName, r.Name)
		for k, v := range r.Labels {
			lset = lset.Set(k, v)
		}
		k := lset.Key()
		if seen[k] {
			return nil, errDuplicate
		}
		seen[k] = true
		out = append(out, tsdb.Series{Labels: lset, Samples: []tsdb.Sample{{V: s.F}}})
	}
	return out, nil
}

// updateAlerts advances the alert state machine with this evaluation's
// result and returns the ALERTS series to store.
func (r *Rule) updateAlerts(vec promql.Vector, ts time.Time) ([]tsdb.Series, error) {
	type result struct {
		lset        labels.Labels
		annotations map[string]string
		value       float64
	}
	results := make(map[string]result, len(vec))
	for _, s := range vec {
		data := templateData{Labels: s.Metric.DropMetricName().Map(), Value: s.F}
		lset := s.Metric.DropMetricName()
		for k, t := range r.labelTmpl {
			lset = lset.Set(k, expand(t, data))
		}
		lset = lset.Set("alertname", r.Name)
		annotations := make(map[string]string, len(r.annotationTmpl))
		for k, t := range r.annotationTmpl {
			annotations[k] = expand(t, data)
		}
		k := lset.Key()
		if _, dup := results[k]; dup {
			return nil, fmt.Errorf("vector contains metrics with the same labelset after applying alert labels")
		}
		results[k] = result{lset, annotations, s.F}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for k, res := range results {
		a := r.alerts[k]
		if a == nil || a.State == StateInactive {
			a = &Alert{Labels: res.lset, State: StatePending, ActiveAt: ts}
			r.alerts[k] = a
		}
		a.Value, a.Annotations = res.value, res.annotations
	}
	var out []tsdb.Series
	for k, a := range r.alerts {
		if _, active := results[k]; !active {
			switch a.State {
			case StatePending:
				delete(r.alerts, k)
			case StateFiring:
				a.State, a.ResolvedAt = StateInactive, ts
			}
			if a.State == StateInactive && ts.Sub(a.ResolvedAt) > resolvedRetention {
				delete(r.alerts, k)
			}
			continue
		}
		if a.State == StatePending && ts.Sub(a.ActiveAt) >= r.For {
			a.State, a.FiredAt = StateFiring, ts
		}
		lset := a.Labels.Set(labels.MetricName, "ALERTS").Set("alertstate", string(a.State))
		out = append(out, tsdb.Series{Labels: lset, Samples: []tsdb.Sample{{V: 1}}})
	}
	return out, nil
}

// alertsToSend returns copies of the alerts due for a notification, and
// marks them sent: firing alerts every resendDelay, and resolved alerts
// until they are dropped. Pending alerts are never sent.
func (r *Rule) alertsToSend(ts time.Time, interval time.Duration) []*Alert {
	if r.Kind != KindAlerting {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*Alert
	for _, a := range r.alerts {
		switch {
		case a.State == StatePending:
			continue
		case a.State == StateInactive && a.ResolvedAt.After(a.LastSentAt):
		case a.LastSentAt.Add(resendDelay).After(ts):
			continue
		}
		a.LastSentAt = ts
		// Alertmanager resolves an alert it hasn't heard about by
		// ValidUntil, so a lost TinyObs doesn't leave alerts firing forever.
		a.ValidUntil = ts.Add(4 * max(resendDelay, interval))
		c := *a
		out = append(out, &c)
	}
	return out
}

// Status snapshots for the API and dashboard.

// GroupStatus describes a group.
type GroupStatus struct {
	Name, File     string
	Interval       time.Duration
	LastEvaluation time.Time
	EvaluationTime time.Duration
	Rules          []RuleStatus
}

// RuleStatus describes a rule.
type RuleStatus struct {
	Kind, Name, Expr string
	For              time.Duration
	Labels           map[string]string
	Annotations      map[string]string
	Health           string
	LastError        string
	LastEvaluation   time.Time
	EvaluationTime   time.Duration
	// Alerts holds the pending and firing alerts, sorted by labels.
	Alerts []Alert
}

// State returns the most severe state of a rule's alerts.
func (r RuleStatus) State() AlertState {
	st := StateInactive
	for _, a := range r.Alerts {
		if a.State == StateFiring {
			return StateFiring
		}
		st = StatePending
	}
	return st
}

// Status returns a snapshot of every group.
func (m *Manager) Status() []GroupStatus {
	out := make([]GroupStatus, len(m.groups))
	for i, g := range m.groups {
		g.mu.Lock()
		gs := GroupStatus{Name: g.Name, File: g.File, Interval: g.Interval, LastEvaluation: g.lastEval, EvaluationTime: g.evalDuration}
		g.mu.Unlock()
		for _, r := range g.rules {
			r.mu.Lock()
			rs := RuleStatus{
				Kind: r.Kind, Name: r.Name, Expr: r.Expr, For: r.For, Labels: r.Labels, Annotations: r.Annotations,
				Health: r.health, LastError: r.lastError, LastEvaluation: r.lastEval, EvaluationTime: r.evalDuration,
			}
			for _, a := range r.alerts {
				if a.State != StateInactive {
					rs.Alerts = append(rs.Alerts, *a)
				}
			}
			r.mu.Unlock()
			sort.Slice(rs.Alerts, func(i, j int) bool { return labels.Compare(rs.Alerts[i].Labels, rs.Alerts[j].Labels) < 0 })
			gs.Rules = append(gs.Rules, rs)
		}
		out[i] = gs
	}
	return out
}

// WriteMetrics writes rule evaluation and notification counters in the
// Prometheus text format, for /metrics.
func (m *Manager) WriteMetrics(b io.Writer) {
	counter := func(name, help string) {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	}
	type row struct {
		group string
		v     uint64
	}
	var evals, fails, missed []row
	for _, g := range m.groups {
		g.mu.Lock()
		evals = append(evals, row{g.Name, g.evaluations})
		fails = append(fails, row{g.Name, g.failures})
		missed = append(missed, row{g.Name, g.missed})
		g.mu.Unlock()
	}
	for _, c := range []struct {
		name, help string
		rows       []row
	}{
		{"tinyobs_rule_evaluations_total", "Rule evaluations, by group.", evals},
		{"tinyobs_rule_evaluation_failures_total", "Rule evaluations that failed, by group.", fails},
		{"tinyobs_rule_group_iterations_missed_total", "Group evaluations skipped because the previous one overran its interval.", missed},
	} {
		counter(c.name, c.help)
		for _, r := range c.rows {
			fmt.Fprintf(b, "%s{rule_group=%s} %d\n", c.name, strconv.Quote(r.group), r.v)
		}
	}
	if m.notifier != nil {
		m.notifier.writeMetrics(b)
	}
}
