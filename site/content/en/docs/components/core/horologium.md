---
title: "Horologium"
weight: 40
description: >
  Triggers periodic ProwJobs when their schedule is due.
---

Horologium is the Prow component that creates ProwJobs for configured
`periodic` jobs. It watches existing ProwJobs, evaluates each periodic job's
schedule, and creates a new ProwJob when the previous run is complete and the
next run is due.

## How Horologium Schedules Jobs

Horologium supports two scheduling modes for periodic jobs:

* `interval`: run after the configured duration has elapsed since the previous
  run. When `minimum_interval` is set, the interval is measured from the
  previous run's completion time.
* `cron`: run when the configured cron schedule fires.

### Spreading interval periodics

By default an `interval` periodic is scheduled relative to the start of its own
previous run. That makes the schedule self-referential: any set of jobs that
ever starts together stays together forever, and the whole group drifts later
as a block. A Prow instance that adds many `interval: 168h` jobs at once, or
restarts Horologium with no ProwJob history, ends up with a weekly herd that
cannot disperse on its own. On large instances this concentrates cloud-quota
and lease demand into a few minutes per week.

Setting `spread_interval_periodics` gives each `interval` periodic a stable
wall-clock slot instead of a relative one:

```yaml
horologium:
  spread_interval_periodics: true
```

A job then runs at `k*interval + phase`, counted from the Unix epoch, where
`phase` is derived from a hash of the job name. Because the Unix epoch was a
Thursday and `168h` is exactly a week, a weekly job acquires a fixed weekday and
time of day and keeps it — as if it had been given a cron expression that nobody
had to write. A job on `interval: 24h` likewise gets a fixed time of day.

Each job still runs exactly as often as before, so no job config changes. What
changes is *when* within the interval it runs. The phase is unique per job name
and identical across restarts and replicas, so a herd disperses after one
interval and never re-forms, and schedules no longer drift.

`minimum_interval` is deliberately unaffected: it is defined relative to the
previous run's *completion*, so it has no fixed grid to anchor to.

Horologium retains the latest ProwJob for each active periodic job so it can
determine whether the next run should start. Sinker uses the same latest-run
information to avoid garbage-collecting the latest active periodic ProwJob.

If a periodic job config includes retry settings, Horologium can also create
retry ProwJobs until the configured attempt limit is reached.

## Configuration

Periodic jobs are configured in the Prow job configuration:

```yaml
periodics:
- name: ci-example-periodic
  interval: 1h
  decorate: true
  spec:
    containers:
    - image: alpine
      command:
      - /bin/sh
      args:
      - -c
      - echo "hello from horologium"
```

Horologium itself reads the `horologium` section of the main Prow configuration.
The main component-specific option is `tick_interval`, which controls how often
Horologium checks whether new periodic jobs need to be created:

```yaml
horologium:
  tick_interval: 1m
```

If `tick_interval` is unset, Horologium checks every minute.

## Required Access

Horologium needs access to the infrastructure cluster to list, watch, and create
ProwJobs in the configured ProwJob namespace.

## CLI Flags

Horologium uses the standard Prow config, Kubernetes, controller-manager, and
instrumentation flags. The most commonly used flags are:

* `--config-path`: Path to the main Prow configuration.
* `--job-config-path`: Path to the job configuration. Can be passed multiple
  times to load the job configuration from several paths, see
  [scaling](/docs/scaling/).
* `--kubeconfig`: Path to the kubeconfig for the infrastructure cluster.
* `--dry-run`: Controls whether Horologium creates ProwJobs. The default is
  `true`; production deployments must set `--dry-run=false`.

Horologium exposes Prometheus metrics under the `horologium` component name.
