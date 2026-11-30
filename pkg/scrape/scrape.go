// Package scrape pulls metrics from targets that expose the Prometheus text
// format, the way Prometheus does, and writes them to storage.
//
// For each target, every scrape interval:
//
//   - The target's /metrics is fetched and parsed. Any failure (connection,
//     HTTP status, malformed body, sample_limit) fails the whole scrape.
//   - Each sample gets the target labels job and instance plus any static
//     labels. A scraped label that collides with a target label is kept as
//     exported_<name>, unless honor_labels is set.
//   - Series that were in the previous scrape but are missing from this one
//     get a staleness marker, as do all of them when the scrape fails, so
//     queries stop returning them at once instead of five minutes later.
//   - The report series up, scrape_duration_seconds and
//     scrape_samples_scraped are written, so failing targets are visible in
//     PromQL (up == 0).
package scrape

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nicktill/tinyobs/pkg/labels"
	"github.com/nicktill/tinyobs/pkg/tsdb"
)

// MaxBodyBytes bounds a target's decompressed response.
const MaxBodyBytes = 64 << 20

// acceptHeader asks for the text format; TinyObs does not parse OpenMetrics
// or protobuf, and targets fall back to text for any client that asks.
const acceptHeader = "text/plain;version=0.0.4;q=1,*/*;q=0.1"

// Manager runs one scrape loop per configured target.
type Manager struct {
	db      *tsdb.DB
	log     *slog.Logger
	targets []*target
}

// NewManager builds a target for every static target in cfg.
func NewManager(db *tsdb.DB, cfg *Config, userAgent string, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{db: db, log: log}
	// Like Prometheus (proxy_from_environment defaults to false), targets are
	// reached directly even when HTTP_PROXY is set: they are usually on a
	// network a proxy can't see. Timeouts come from each scrape's context.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{Transport: transport}
	for _, j := range cfg.ScrapeConfigs {
		for _, sc := range j.StaticConfigs {
			for _, addr := range sc.Targets {
				lm := map[string]string{}
				for k, v := range sc.Labels {
					lm[k] = v
				}
				lm["job"] = j.JobName
				lm["instance"] = addr
				m.targets = append(m.targets, &target{
					job:       j,
					url:       j.Scheme + "://" + addr + j.MetricsPath,
					labels:    labels.FromMap(lm),
					client:    client,
					userAgent: userAgent,
					health:    HealthUnknown,
				})
			}
		}
	}
	return m
}

// Run scrapes every target until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, t := range m.targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.run(ctx, m.db, m.log)
		}()
	}
	wg.Wait()
}

// Targets returns the current state of every target.
func (m *Manager) Targets() []TargetStatus {
	out := make([]TargetStatus, len(m.targets))
	for i, t := range m.targets {
		out[i] = t.status()
	}
	return out
}

// Health is a target's state after its most recent scrape.
type Health string

// Target health values, as in Prometheus's /api/v1/targets.
const (
	HealthUnknown Health = "unknown"
	HealthUp      Health = "up"
	HealthDown    Health = "down"
)

// TargetStatus is a snapshot of one target.
type TargetStatus struct {
	Job            string
	URL            string
	Labels         labels.Labels
	Health         Health
	LastError      string
	LastScrape     time.Time
	LastDuration   time.Duration
	LastSamples    int
	ScrapeInterval time.Duration
	ScrapeTimeout  time.Duration
}

type target struct {
	job       *JobConfig
	url       string
	labels    labels.Labels // job, instance and static labels
	client    *http.Client
	userAgent string

	// prev holds the series written by the last scrape that carried no
	// explicit timestamp, keyed by labelsKey. They get staleness markers
	// when they disappear. Only the scrape loop touches it.
	prev map[string]labels.Labels

	mu           sync.Mutex
	health       Health
	lastError    string
	lastScrape   time.Time
	lastDuration time.Duration
	lastSamples  int
}

func (t *target) status() TargetStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TargetStatus{
		Job:            t.job.JobName,
		URL:            t.url,
		Labels:         t.labels,
		Health:         t.health,
		LastError:      t.lastError,
		LastScrape:     t.lastScrape,
		LastDuration:   t.lastDuration,
		LastSamples:    t.lastSamples,
		ScrapeInterval: time.Duration(t.job.ScrapeInterval),
		ScrapeTimeout:  time.Duration(t.job.ScrapeTimeout),
	}
}

// offset spreads targets across the interval deterministically, so that
// many targets don't all fire at once and each one keeps a steady phase
// across restarts.
func (t *target) offset(now time.Time) time.Duration {
	interval := time.Duration(t.job.ScrapeInterval)
	h := fnv.New64a()
	h.Write([]byte(t.job.JobName + "\xff" + t.url))
	phase := time.Duration(h.Sum64() % uint64(interval))
	elapsed := time.Duration(now.UnixNano() % int64(interval))
	wait := phase - elapsed
	if wait < 0 {
		wait += interval
	}
	return wait
}

func (t *target) run(ctx context.Context, db *tsdb.DB, log *slog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(t.offset(time.Now())):
	}
	tick := time.NewTicker(time.Duration(t.job.ScrapeInterval))
	defer tick.Stop()
	for {
		t.scrapeAndStore(ctx, db, log, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// scrapeAndStore runs one scrape and writes its samples, staleness markers
// and report series in a single commit.
func (t *target) scrapeAndStore(ctx context.Context, db *tsdb.DB, log *slog.Logger, start time.Time) {
	samples, meta, err := t.scrape(ctx)
	if ctx.Err() != nil {
		// Shutting down. Recording up=0 here would claim the target failed.
		return
	}
	duration := time.Since(start)
	ts := start.UnixMilli()

	app := db.Appender()
	cur := map[string]labels.Labels{}
	if err == nil {
		for _, s := range samples {
			lset := t.targetLabels(s.Labels)
			st := ts
			if s.HasT && *t.job.HonorTimestamps {
				st = s.T
			} else {
				cur[labelsKey(lset)] = lset
			}
			app.Append(lset, st, s.V)
		}
	}
	for k, lset := range t.prev {
		if _, ok := cur[k]; !ok {
			app.Append(lset, ts, tsdb.StaleNaN)
		}
	}
	t.prev = cur

	up := 1.0
	if err != nil {
		up = 0
	}
	report := func(name string, v float64) {
		app.Append(t.labels.Set(labels.MetricName, name), ts, v)
	}
	report("up", up)
	report("scrape_duration_seconds", duration.Seconds())
	report("scrape_samples_scraped", float64(len(samples)))

	res, cerr := app.Commit()
	if err == nil {
		for name, md := range meta {
			db.SetMetadata(name, md)
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastScrape, t.lastDuration, t.lastSamples = start, duration, len(samples)
	switch {
	case err != nil:
		t.health, t.lastError = HealthDown, err.Error()
	case cerr != nil:
		t.health, t.lastError = HealthDown, "storage: "+cerr.Error()
	case res.NumRejected() > 0:
		// The scrape worked; storage refused some samples (series limits,
		// out-of-order timestamps). They are counted in
		// tinyobs_samples_rejected_total; say so here too, where someone
		// debugging this target will look.
		t.health = HealthUp
		t.lastError = fmt.Sprintf("%d samples rejected by storage: %v", res.NumRejected(), res.FirstError)
	default:
		t.health, t.lastError = HealthUp, ""
	}
	if cerr != nil {
		log.Error("storing scrape", "job", t.job.JobName, "target", t.url, "err", cerr)
	}
}

// scrape fetches and parses the target's metrics.
func (t *target) scrape(ctx context.Context) ([]Sample, map[string]tsdb.Metadata, error) {
	timeout := time.Duration(t.job.ScrapeTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64))
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("server returned HTTP status %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "application/openmetrics-text") || strings.HasPrefix(ct, "application/vnd.google.protobuf") {
		return nil, nil, fmt.Errorf("unsupported exposition format %q; TinyObs reads the Prometheus text format", ct)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > MaxBodyBytes {
		return nil, nil, fmt.Errorf("response is larger than %d bytes", MaxBodyBytes)
	}
	samples, meta, err := ParseText(body)
	if err != nil {
		return nil, nil, err
	}
	if lim := t.job.SampleLimit; lim > 0 && len(samples) > lim {
		return nil, nil, fmt.Errorf("sample_limit exceeded: %d samples, limit %d", len(samples), lim)
	}
	return samples, meta, nil
}

// targetLabels attaches the target's labels to a scraped label set. With
// honor_labels the scraped value wins a conflict; otherwise the scraped label
// is renamed exported_<name> (repeatedly, if that is taken too).
func (t *target) targetLabels(ls labels.Labels) labels.Labels {
	for _, tl := range t.labels {
		v := ls.Get(tl.Name)
		switch {
		case v == "":
		case t.job.HonorLabels:
			continue
		default:
			name := "exported_" + tl.Name
			for ls.Has(name) {
				name = "exported_" + name
			}
			ls = ls.Set(name, v)
		}
		ls = ls.Set(tl.Name, tl.Value)
	}
	return ls
}

// labelsKey is an exact, collision-free key for a label set.
func labelsKey(ls labels.Labels) string {
	var b strings.Builder
	for _, l := range ls {
		b.WriteString(l.Name)
		b.WriteByte(0xff)
		b.WriteString(l.Value)
		b.WriteByte(0xff)
	}
	return b.String()
}
