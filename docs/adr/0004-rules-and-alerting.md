# ADR 0004: Rules and alerting

Status: accepted
Date: 2026-11-30

## Context

TinyObs could show that something was wrong, but only to someone looking.
The V2 design listed alerting under "what we will not build"; scraping
([ADR 0003](0003-scrape-configuration.md)) changed that, because a server
that pulls from targets is the natural place to evaluate `up == 0`. The
config file already accepted `evaluation_interval` and rejected
`rule_files` by name.

## Decision

Implement Prometheus recording and alerting rules, in Prometheus's rule file
format, and send alerts to Alertmanager's v2 API. Do not build notification
routing, silencing or grouping: that is Alertmanager's job.

- **Configuration.** `rule_files` (globs, relative to the config file) and
  `alerting.alertmanagers` with `static_configs`, `scheme`, `path_prefix`
  and `timeout`. The whole-file config moved from `pkg/scrape` to
  `pkg/config`, since it is no longer only about scraping.
- **Strict loading.** Every expression is parsed and type-checked (instant
  vector or scalar), every template parsed, and unknown fields
  (`keep_firing_for`, `limit`, `query_offset`) rejected, at startup. The
  error names the file, group and rule. An alerting rule that silently fails
  to load is an alert that never fires.
- **Evaluation** follows Prometheus. Each group runs at timestamps aligned
  to its interval plus a fixed per-group offset. Rules run in order and each
  commits before the next, so a rule can read a recording rule above it at
  the same timestamp. Overrunning evaluations skip missed slots and count
  them, rather than evaluating back to back.
- **Alert state** is `inactive → pending → firing`, keyed by the alert's
  label set after templating. `ALERTS{alertstate}` is written each
  evaluation. Series a rule stops producing get staleness markers; a failed
  evaluation writes nothing and marks nothing stale.
- **Notifications** reproduce Prometheus's resend rules: firing alerts every
  minute, resolved alerts immediately and then until 15 minutes after
  resolution, `endsAt` four resend intervals ahead so Alertmanager expires
  alerts from a TinyObs that died. Delivery is a bounded queue drained by
  one goroutine. Evaluation never waits on the network; overflow drops the
  oldest alerts and counts them.
- **Templates** support `$labels`, `$value` and the `humanize*` functions.
  Functions that need query access (`query`, `first`) are not provided;
  using them is a load error.

## Consequences

- Alert state is in memory. After a restart, pending alerts start their
  `for` again, and firing alerts re-fire after `for`. Prometheus restores
  state from `ALERTS_FOR_STATE`; TinyObs could too, and that is the natural
  next step if restarts during long `for` periods matter to anyone.
- Rules share the query engine's concurrency limit (8) with users. A slow
  dashboard can delay rule evaluation; missed iterations are counted in
  `tinyobs_rule_group_iterations_missed_total`.
- Failures log once on transition (failing, error changed, recovered), not
  every evaluation; the count is in
  `tinyobs_rule_evaluation_failures_total`, which the shipped `rules.yml`
  alerts on.

## Alternatives considered

- **Webhook notifications instead of Alertmanager.** Simpler to set up for
  one person, but it means building grouping, inhibition and repeat logic
  that Alertmanager already does well, and it is not what anyone migrating
  from Prometheus expects.
- **Evaluate at wall-clock time.** Simpler, but evaluation timestamps would
  drift and differ between groups, making recorded series misalign with
  each other.
