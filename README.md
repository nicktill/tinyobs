# TinyObs

**A Prometheus-compatible metrics server you can read end to end.**

[Website](https://nicktill.com/tinyobs/) · [Docs](https://nicktill.com/tinyobs/docs/) · [Design notes](docs/design/v2.md)

[![CI](https://github.com/nicktill/tinyobs/actions/workflows/ci.yml/badge.svg)](https://github.com/nicktill/tinyobs/actions/workflows/ci.yml)
[![Go 1.23+](https://img.shields.io/badge/Go-1.23+-00ADD8?style=flat&logo=go)](https://go.dev/)
[![MIT License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

![TinyObs dashboard](screenshots/dashboard.png)

TinyObs is one Go binary with an embedded store and dashboard. It scrapes `/metrics` endpoints from a
`prometheus.yml`-style config, speaks PromQL (verified against Prometheus's own test suite), evaluates
recording and alerting rules and sends alerts to Alertmanager, serves the Prometheus HTTP API so Grafana
works unchanged, accepts remote write, and enforces real cardinality and retention limits. The whole
thing is about 7,600 lines of Go.

## Quick start

```bash
git clone https://github.com/nicktill/tinyobs && cd tinyobs

make docker-demo            # server + example app generating traffic
# or, without Docker:
make server                 # terminal 1: scrapes the targets in tinyobs.yml (TinyObs itself, by default)
go run ./cmd/example        # terminal 2

open http://localhost:8080  # dashboard
```

## What's inside

| Package | Lines | What it does |
|---|---:|---|
| `pkg/promql` | 2,662 | Lexer, parser and evaluator, checked against upstream `promqltest` |
| `pkg/tsdb` | 881 | BadgerDB storage, label index, retention, cardinality limits |
| `pkg/sdk` | 875 | Go client: counters, gauges, histograms, HTTP middleware |
| `pkg/rules` | 828 | Recording and alerting rules, templates, Alertmanager notifications |
| `pkg/api` | 817 | Prometheus HTTP API and remote write |
| `pkg/server` | 480 | Wiring, retention, request metrics, `/metrics` self-monitoring |
| `pkg/scrape` | 459 | Scrape loops, text-format parser, staleness |
| `pkg/labels` | 322 | Label sets, matchers, validation |
| `pkg/config` | 266 | The `prometheus.yml` subset, strictly validated |

Lines of Go excluding tests, comments and blank lines. `web/` holds the dashboard (compiled into the
binary, with Chart.js vendored, so it works offline), `site/` the website.

## Getting metrics in

**Scraping.** Anything that exposes Prometheus metrics (client_golang, prom-client, the Python client,
Micrometer, node_exporter) can be scraped. The config is a subset of `prometheus.yml`, so existing
`scrape_configs` work as they are:

```yaml
# tinyobs.yml; start with TINYOBS_CONFIG=tinyobs.yml
global:
  scrape_interval: 15s
scrape_configs:
  - job_name: api
    static_configs:
      - targets: [localhost:9100]
        labels: {env: dev}
```

Scraping follows Prometheus's semantics: `job` and `instance` labels (a conflicting scraped label is
kept as `exported_job`, unless `honor_labels`), `up` and `scrape_duration_seconds` per target,
`sample_limit`, and staleness markers. A series that disappears from a target, or a target that goes
down, stops being returned at the next scrape instead of lingering for five minutes. A setting
TinyObs doesn't implement (`relabel_configs`, service discovery) is an error naming it, never
silently ignored. The dashboard's targets view, and `/api/v1/targets`, show why a target is failing.

**Go SDK.** Instruments update memory; the client reports every series once per flush interval.

```go
client, _ := sdk.New(sdk.ClientConfig{
    Service:  "my-app",
    Endpoint: "http://localhost:8080/v1/ingest",
})
client.Start(ctx)
defer client.Stop()

mux := http.NewServeMux()
mux.HandleFunc("GET /users/{id}", getUser)
handler := httpx.Middleware(client)(mux) // http_requests_total, http_request_duration_seconds

client.Counter("errors_total").Inc("type", "api_error")
client.Gauge("queue_depth").Set(42)
client.Histogram("job_seconds").Observe(1.7)
```

The middleware labels requests by the matched route pattern (`/users/{id}`) and collapses 404s into
one value, so IDs in URLs and scanners can't create new series.

**Remote write.** Prometheus, Grafana Alloy, the OpenTelemetry Collector and vmagent can push directly:

```yaml
remote_write:
  - url: http://localhost:8080/api/v1/write
```

## Querying

TinyObs serves the [Prometheus HTTP API](https://prometheus.io/docs/prometheus/latest/querying/api/).
Add it to Grafana as a Prometheus data source at `http://localhost:8080`, or use curl:

```bash
curl -s localhost:8080/api/v1/query \
  --data-urlencode 'query=histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket[5m])))'
```

The dashboard's chart view takes any PromQL expression too:

![Query view](screenshots/query.png)

| Endpoint | Purpose |
|---|---|
| `/api/v1/query`, `/api/v1/query_range` | PromQL |
| `/api/v1/series`, `/api/v1/labels`, `/api/v1/label/<name>/values` | Series and label discovery |
| `/api/v1/metadata` | Metric type and help text |
| `/api/v1/targets` | Scrape targets: health, last error, duration |
| `/api/v1/rules`, `/api/v1/alerts` | Rule health and errors; pending and firing alerts |
| `/api/v1/status/tsdb`, `/api/v1/status/buildinfo` | Heaviest metrics and labels, version |
| `POST /api/v1/write` | Prometheus remote write 1.0 |
| `POST /v1/ingest` | Go SDK ingest |
| `/metrics` | TinyObs's own metrics |
| `/-/healthy`, `/-/ready` | Health checks |

**PromQL.** Every supported feature returns what Prometheus returns (`make promql-compat` runs
Prometheus's test suite). Anything else is an explicit "not supported" error, never a guess.

- Supported: selectors, range vectors, `offset`, subqueries; arithmetic, comparison and set operators
  with `on`/`ignoring`/`group_left`/`group_right`; `sum avg min max count group stddev stdvar topk
  bottomk quantile`; `rate irate increase delta idelta deriv predict_linear resets changes`,
  `*_over_time`, `histogram_quantile` (classic histograms), math, date and label functions.
- Not supported: native histograms, the `@` modifier, duration expressions, `count_values`,
  `limitk`, `holt_winters`, `sort_by_label`.

## Rules and alerts

Rule files use Prometheus's format, listed under `rule_files` in the config. The shipped
[`rules.yml`](rules.yml) alerts on down targets and on TinyObs itself: rejected samples, nearing the
series limit, failing retention, failing rules.

```yaml
groups:
  - name: api
    rules:
      - record: job:http_errors:ratio5m
        expr: sum by (job) (rate(http_requests_total{code=~"5.."}[5m])) / sum by (job) (rate(http_requests_total[5m]))
      - alert: HighErrorRate
        expr: job:http_errors:ratio5m > 0.05
        for: 10m
        labels: {severity: page}
        annotations:
          summary: "{{ $labels.job }} is failing {{ $value | humanizePercentage }} of requests"
```

Evaluation follows Prometheus. Rules in a group run in order at one aligned timestamp, so a rule can
use the series a recording rule above it just wrote. Alerts go pending, then firing after `for`, and
are stored as `ALERTS{alertstate}`. Series a rule stops producing get staleness markers. A file that
fails to parse, uses an unknown template function, or sets something TinyObs doesn't implement
(`keep_firing_for`, `limit`) stops startup with the file, group and rule named, so a typo can't
silently disable an alert.

With `alerting.alertmanagers` set, firing alerts are posted to Alertmanager's v2 API, re-sent every
minute while firing, and sent once more when they resolve. Sending happens on a bounded queue, so a
slow Alertmanager never delays evaluation. The dashboard's **alerts** view shows pending and firing
alerts, and every rule's last error. Alert state is kept in memory: after a restart, a pending alert
starts its `for` again.

## Guardrails

- **Cardinality.** A global series cap and a per-metric cap, so one runaway label is rejected on its
  own instead of starving every other metric.
- **Retention.** Time-based, applied hourly without pausing ingestion. Disk stays predictable:
  `series × samples per series in the window × ~14 bytes`.
- **Nothing dropped silently.** Every rejected sample is counted by reason in
  `tinyobs_samples_rejected_total{reason}` on `/metrics`; `/api/v1/status/tsdb` names the metric
  responsible.
- **Queries.** Each query is limited in samples loaded and time taken, and at most 8 run at once.
- **Scrapes.** `sample_limit` per job fails a scrape that would flood storage; a response is
  capped at 64 MiB.

**Self-monitoring.** `/metrics` reports series against both limits, rejected samples by reason,
request latency per route (`tinyobs_http_request_duration_seconds`), retention health, rule
evaluation failures and Alertmanager delivery. The default `tinyobs.yml` scrapes TinyObs itself and
loads `rules.yml`, which alerts on these:

```promql
rate(tinyobs_samples_rejected_total[5m]) > 0          # data is being dropped
tinyobs_series / tinyobs_series_limit > 0.8           # about to be
increase(tinyobs_retention_failures_total[3h]) > 0    # disk will grow
rate(tinyobs_rule_evaluation_failures_total[5m]) > 0  # an alert can't fire
histogram_quantile(0.99, sum by (le, handler) (rate(tinyobs_http_request_duration_seconds_bucket[5m])))
```

## Configuration

| Variable | Default | Description |
|---|---|---|
| `TINYOBS_CONFIG` | unset | Config file: scrape targets, rule files, Alertmanagers (see `tinyobs.yml`) |
| `TINYOBS_LISTEN` | `127.0.0.1:8080` | Listen address. The Docker image uses `0.0.0.0:8080` |
| `PORT` | `8080` | Port, when `TINYOBS_LISTEN` is unset |
| `TINYOBS_AUTH_TOKEN` | unset | Bearer token required on `/api/v1/write` and `/v1/ingest` |
| `TINYOBS_DATA_DIR` | `./data/tinyobs-v2` | Data directory |
| `TINYOBS_RETENTION` | `72h` | How long samples are kept |
| `TINYOBS_MAX_SERIES` | `50000` | Total series limit |
| `TINYOBS_MAX_SERIES_PER_METRIC` | `10000` | Series limit per metric name |
| `TINYOBS_MAX_MEMORY_MB` | `64` | Storage memory budget |
| `TINYOBS_WEB_DIR` | unset | Serve the dashboard from this directory instead of the binary, for UI work |

**Security.** Reads are open so the dashboard and Grafana need no setup. TinyObs listens on loopback
by default and warns if it's exposed without a token. To accept writes from other hosts, set
`TINYOBS_AUTH_TOKEN` (the SDK sends it from `ClientConfig.APIKey`, Prometheus from
`remote_write.authorization`) and keep the port on a private network.

**Staleness.** Scraped series end the moment they disappear or their target goes down. Pushed series
(SDK, remote write) have no scrape to fail: when a service stops, they keep their last value for the
5-minute lookback window, then drop out of instant queries.

## When to use it

Local development, side projects, single-host services, CI performance checks, and learning how a
TSDB and PromQL actually work. For highly available production monitoring, multi-tenancy or
long-term storage, use Prometheus, Thanos or Mimir.

## Development

```bash
make test            # go test -race ./...
make promql-compat   # Prometheus's PromQL test suite
go run ./cmd/server
```

Docker: `make docker-up`, `make docker-demo`, `make docker-down`, `make docker-logs`.
More in [QUICK_START.md](QUICK_START.md), [docs/design/v2.md](docs/design/v2.md) and [docs/adr/](docs/adr/).

## License

MIT. Built by [@nicktill](https://github.com/nicktill).
