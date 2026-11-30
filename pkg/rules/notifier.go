package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/nicktill/tinyobs/pkg/config"
)

// queueCapacity bounds the alerts waiting to be sent. Evaluation never
// blocks on Alertmanager; when it is slow or down, the oldest backlog is
// what gets dropped, and counted.
const queueCapacity = 10_000

// Notifier sends alerts to Alertmanager's v2 API.
type Notifier struct {
	targets []amTarget
	client  *http.Client
	log     *slog.Logger

	mu      sync.Mutex
	queue   []*Alert
	wake    chan struct{}
	sent    uint64
	errors  uint64
	dropped uint64
}

type amTarget struct {
	url     string
	timeout time.Duration
}

// NewNotifier returns a notifier for the configured Alertmanagers, or nil if
// there are none.
func NewNotifier(cfg config.AlertingConfig, log *slog.Logger) *Notifier {
	n := &Notifier{client: &http.Client{}, log: log, wake: make(chan struct{}, 1)}
	for _, am := range cfg.Alertmanagers {
		for _, u := range am.URLs() {
			n.targets = append(n.targets, amTarget{u, time.Duration(am.Timeout)})
		}
	}
	if len(n.targets) == 0 {
		return nil
	}
	if n.log == nil {
		n.log = slog.Default()
	}
	return n
}

// Send queues alerts. It never blocks.
func (n *Notifier) Send(alerts []*Alert) {
	n.mu.Lock()
	n.queue = append(n.queue, alerts...)
	if over := len(n.queue) - queueCapacity; over > 0 {
		n.queue = n.queue[over:]
		n.dropped += uint64(over)
	}
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Run delivers queued alerts until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		}
		n.mu.Lock()
		batch := n.queue
		n.queue = nil
		n.mu.Unlock()
		if len(batch) > 0 {
			n.deliver(ctx, batch)
		}
	}
}

// amAlert is an alert in Alertmanager's v2 API.
type amAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL,omitempty"`
}

// deliver posts the batch to every Alertmanager, as Prometheus does: each
// one deduplicates and routes on its own, and an HA pair gossips between
// them.
func (n *Notifier) deliver(ctx context.Context, batch []*Alert) {
	payload := make([]amAlert, len(batch))
	for i, a := range batch {
		end := a.ValidUntil
		if a.State == StateInactive {
			end = a.ResolvedAt
		}
		payload[i] = amAlert{Labels: a.Labels.Map(), Annotations: a.Annotations, StartsAt: a.FiredAt, EndsAt: end}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		n.log.Error("encoding alerts", "err", err)
		return
	}
	for _, t := range n.targets {
		if err := n.post(ctx, t, body); err != nil {
			if ctx.Err() != nil {
				return
			}
			n.mu.Lock()
			n.errors += uint64(len(batch))
			n.mu.Unlock()
			n.log.Warn("sending alerts to Alertmanager", "url", t.url, "alerts", len(batch), "err", err)
			continue
		}
		n.mu.Lock()
		n.sent += uint64(len(batch))
		n.mu.Unlock()
	}
}

func (n *Notifier) post(ctx context.Context, t amTarget, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP status %s", resp.Status)
	}
	return nil
}

func (n *Notifier) writeMetrics(w io.Writer) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range []struct {
		name, help, typ string
		v               uint64
	}{
		{"tinyobs_notifications_sent_total", "Alerts delivered to an Alertmanager (one per alert per Alertmanager).", "counter", n.sent},
		{"tinyobs_notifications_errors_total", "Alerts that failed to reach an Alertmanager.", "counter", n.errors},
		{"tinyobs_notifications_dropped_total", "Alerts dropped because the send queue was full.", "counter", n.dropped},
		{"tinyobs_notifications_queue_length", "Alerts waiting to be sent.", "gauge", uint64(len(n.queue))},
	} {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", c.name, c.help, c.name, c.typ, c.name, c.v)
	}
}
