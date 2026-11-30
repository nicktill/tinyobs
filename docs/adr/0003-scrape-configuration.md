# ADR 0003: Scrape configuration

Status: accepted
Date: 2026-11-30

## Context

The V2 design ([section 6](../design/v2.md#6-ingestion)) made Prometheus
scraping the first ingestion path. It proposed a repeatable `--scrape
host:port` flag. V2 shipped with remote write and the SDK instead, so an
application exposing `/metrics` could only reach TinyObs through a second
agent (Prometheus or Alloy, remote-writing). The staleness marker existed in
storage, but nothing wrote it.

## Decision

Targets are configured with a file, `TINYOBS_CONFIG`, that is a strict subset
of `prometheus.yml`:

- `global.scrape_interval`, `global.scrape_timeout`; `evaluation_interval` is
  accepted and has no effect, because nearly every `prometheus.yml` sets it.
- Per job: `job_name`, `scrape_interval`, `scrape_timeout`, `metrics_path`,
  `scheme`, `honor_labels`, `honor_timestamps`, `sample_limit` and
  `static_configs`.

Any other setting is an error that names it and its line. Semantics follow
Prometheus: `job`/`instance` target labels and `exported_` renaming, the
`up`/`scrape_duration_seconds`/`scrape_samples_scraped` report series,
staleness markers on disappearance and on failure, a whole scrape failing on
any parse error, and targets spread across the interval by a hash of their
URL.

Only the text format (0.0.4) is parsed. Every client library serves it to a
scraper that asks for it, and TinyObs asks for it.

## Consequences

- An existing `prometheus.yml` either loads and behaves the same, or fails with
  a precise reason. It never loads and quietly behaves differently. That
  matters most for `relabel_configs`: ignoring it would store different series
  than Prometheus would, a plausible wrong answer (principle 1).
- The default interval is 15 s, not Prometheus's 1 m, because the dashboard is
  for watching an application now. It only applies when a file sets none.
- Series that disappear are gone from queries at the next scrape, not after
  the 5-minute lookback. Pushed series still use the lookback.
- A staleness marker never creates a series, so marking a series that was
  rejected by a limit doesn't sneak it past the limit.
- On shutdown, scrape loops stop before the HTTP server. Otherwise TinyObs
  scraping itself would record `up=0` on every clean restart.

## Alternatives considered

- **`--scrape` flags (the design's proposal).** Simpler for one target, but
  every other setting would need its own flag. People already have
  `prometheus.yml` files.
- **Load `prometheus.yml` and ignore what isn't supported.** More files would
  load, but some would produce different data than Prometheus without any sign.
- **OpenMetrics.** Adds exemplars, `_created` series and a second parser. No
  client requires it.
