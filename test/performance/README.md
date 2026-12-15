# Tekton Results — Performance Benchmark Framework

A repeatable benchmark for measuring **store** (write/ingest) and **query**
(read/list) performance of Tekton Results — separately and in parallel — always
starting from an identical, versioned seed dataset. It drives the **real deployed
API** only (gRPC for writes, REST/gRPC for reads); it never touches the database
directly.

Use it to prove improvement and catch regressions across schema changes (metadata
columns, label tables, indexes) and new code paths.

```
generator/     deterministic PipelineRun/TaskRun generator + golden DatasetDefinition
metrics/       latency percentiles, error-by-code counters, throughput (importable)
report/        JSON report schema + metadata capture (importable)
benchmark/     cobra "bench" CLI + store/query/mixed/load drivers (package main)
datasets/      dataset specs (see seed-small.md)
environments/  kind cluster + install automation (local & external DB)
kustomize/     benchmark deployment overlays with API client rate limits
```

## Prerequisites

- A running Tekton Results deployment. The benchmark reaches it over the
  address in `<API_SERVER_ADDR>` (default `https://localhost:8080`).
- A CA certificate (to verify the API server's TLS certificate) and a service
  account token with access to the Results API. Both are **required** — the
  benchmark always verifies TLS; there is no insecure/skip-verification mode.
  The install scripts under
  [`environments/kind/`](../test/performance/environments/kind/) print their
  paths.
- Go >= 1.26.

You do not need database credentials. The benchmark only speaks to the API.


## Quick start (tier-1 kind, local DB)

```bash
# 1. Cluster + install with fixed Postgres tuning
./test/performance/environments/kind/00-kind-up.sh
./test/performance/environments/kind/01-install-localdb.sh
```

Both benchmark installers share the settings in
[`api-client-tuning/kustomization.yaml`](kustomize/api-client-tuning/kustomization.yaml).
Edit `K8S_QPS`, `K8S_BURST`, and `AUTH_DISABLE` directly in that file, then rerun
the appropriate installer to apply the changes. These values are API container
environment variables that override its config-file defaults.

The default values are `K8S_QPS=500`, `K8S_BURST=1000`, and `AUTH_DISABLE=false`.
To bypass the API's Kubernetes authentication and RBAC checks for a benchmark,
change the `AUTH_DISABLE` entry to `value: "true"`. TLS remains enabled; use the
usual benchmark certificate and token arguments.

The local-DB overlay extends the e2e deployment; the
[`external-db` overlay](kustomize/external-db/) deploys without in-cluster Postgres.
To inspect the manifests before installing:

```bash
kubectl kustomize test/performance/kustomize
kubectl kustomize test/performance/kustomize/external-db
```

Check if the api server address, certificate and token paths
environment variables (should have been exposed by the
previously executed 01-install-localdb.sh script):

```bash
export SSL_CERT_PATH=/tmp/tekton-results/ssl
export SA_TOKEN_PATH=/tmp/tekton-results/tokens
export API_SERVER_ADDR=https://localhost:8080
```
Load the versioned seed dataset through the API and verify its row counts
against the golden definition:

```bash
# 2. Load + verify the seed dataset through the API
go run ./test/performance/benchmark load --verify \
--cert "${SSL_CERT_PATH}/tekton-results-cert.pem" \
--token "${SA_TOKEN_PATH}/all-namespaces-admin-access"

# 3. Benchmark — each command prints its JSON report to stdout
go run ./test/performance/benchmark store  \
--cert "${SSL_CERT_PATH}/tekton-results-cert.pem" \
--token "${SA_TOKEN_PATH}/all-namespaces-admin-access"

go run ./test/performance/benchmark query  \
--cert "${SSL_CERT_PATH}/tekton-results-cert.pem" \
--token "${SA_TOKEN_PATH}/all-namespaces-admin-access" \
--transport both

# store already wrote the live range above; mixed's writers reuse the same
# deterministic UIDs and will collide with it (AlreadyExists) unless that data
# is cleared first — see "Cleaning up write data between runs" below.
go run ./test/performance/benchmark mixed  \
--cert "${SSL_CERT_PATH}/tekton-results-cert.pem" \
--token "${SA_TOKEN_PATH}/all-namespaces-admin-access" \
--concurrency 8 --read-ratio 3 --write-ratio 1 \
--duration 60
```

## Subcommands

| Command   | What it measures                                                        |
| --------- | ---------------------------------------------------------------------- |
| `load`    | Benchmarks the gRPC loading throughput of the seed dataset via the API; `--verify` checks row counts against the golden definition. |
| `store`   | Write/ingest — benchmarks the watcher lifecycle (CreateResult → CreateRecord(pending) → 1–3 UpdateRecord → UpdateResult → 2–15 child records) over the **live** UID range. |
| `query`   | Read/list — a fixed CEL query mix (by status, recent window, by type, by label) against the **seed** range, paginated. `--transport grpc\|rest\|both`. |
| `mixed`   | Writers (live range) and readers (seed range) in parallel; sized by `--read-ratio`/`--write-ratio`. |
| `dataset` | Emits the golden `DatasetDefinition` JSON — no cluster required. |
| `compare` | Accepts a benchmark report only when matching compliance evidence passed. |

`load`, `store`, `query`, and `mixed` print the JSON benchmark report to stdout
only — there is no `--output` flag. Redirect stdout yourself if you want to keep
a report, e.g. `... store ... > store.json`; it can also be piped directly to
tools such as `jq`.

`load` and `store` accept `--debug`, which prints the per-instance send log
(instance UIDs, record names, and operation status codes) to stderr after the
run — a debugging aid for ingest verification, not part of the report contract
on stdout. It is printed before `--verify` runs, so it's available even if
verification fails.

`load`, `store`, and `mixed` also accept `--send-log <path>`. This writes the
same stable JSON data to a separate file for the compliance suite. Unlike
`--debug`, it is intended to be consumed by another tool.

Every `load` report includes `metrics.seed_load` with `total_instances`,
`failed_instances`, and `error_rate_percent`.
An instance comprises one PipelineRun and its child TaskRuns; any error while
writing its Result, PipelineRun, or children counts that instance once.
`AlreadyExists` responses tolerated by the loader do not count as failed
instances. The summary describes write outcomes, not an actual missing-row count.
Write errors do not fail the command; `--verify` still fails if the stored row
counts do not match the golden definition. See [Investigating seed-load errors](#investigating-seed-load-errors)
for how to find the underlying error in API and Postgres logs.

## Cleaning up write data between runs

`store` and `mixed` write to a deterministic **live** UID range derived only
from `--seed`, `--count`, and `--namespaces` (see
[Dataset determinism](#dataset-determinism)) — not from anything unique to the
invocation. Running `store` or `mixed` again against a cluster that already has
that live range loaded reuses the exact same Result/Record names, so
`create_result`, `create_record`, and `create_child_record` all return
`AlreadyExists`. `create_result` and `create_child_record` tolerate this (the
result is recorded as `OK` in both metrics and the send log), but
`create_record` does not. When `create_record` fails, its update RPCs are
skipped because no record or etag is available. A stale live range makes a
rerun's metrics unreliable, not just noisy — clear it first.

Against the bundled local-DB deployment, truncate the write tables (this clears
rows, not the schema, and is safe to run between any two write-benchmark
invocations):

```bash
kubectl exec -n tekton-pipelines statefulset/tekton-results-postgres -- \
  bash -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" \
    -c "TRUNCATE TABLE records, results CASCADE;"'
```

For the external-DB overlay, truncate the same two tables through whatever
client/role your external database provides.

## Common flags

Defaults come from the same environment variables the e2e suite uses.

| Flag              | Default                              | Env               |
| ----------------- | ------------------------------------ | ----------------- |
| `--server-addr`   | `https://localhost:8080`             | `API_SERVER_ADDR` |
| `--server-name`   | `tekton-results-api-service…svc…`    | `API_SERVER_NAME` |
| `--cert`          | — (required)                         | `SSL_CERT_FILE`   |
| `--token`         | —                                    | `SA_TOKEN_FILE`   |
| `--concurrency`   | `8`                                  |                   |
| `--count`         | `1000` (count-bounded runs)          |                   |
| `--duration`      | `0` (count-bounded)                 |                   |
| `--seed`          | `42`                                 |                   |
| `--namespaces`    | `50`                                 |                   |
| `--child-min/max` | `2` / `15`                           |                   |
| `--db-type`    | `local`                              | `BENCH_DB_TYPE`   |

Without `--duration`, `query` attempts `--count` complete paginated queries in
total across all workers (default `1000`), then writes its report. Each page
request is measured separately, so the report's operation count can exceed
`--count`. With `--transport both`, successful queries alternate between gRPC and
REST; all pages of a query use the same transport. A positive `--duration`
repeats queries for that many seconds instead of applying the query count limit.
In `mixed` mode, zero duration stops readers after all writers finish the live
dataset; a positive duration keeps the timed reader workload.

### Mixed read/write ratios

The `mixed` subcommand divides the `--concurrency` worker budget in number of workers
between readers and writers using these flags:

| Flag | Default | Meaning |
| ---- | ------- | ------- |
| `--read-ratio` | `3` | Reader share of the worker budget. |
| `--write-ratio` | `1` | Writer share of the worker budget. |

With `--concurrency 8`, the default 3:1 ratio starts **6 readers and 2 writers**,
as shown in the quick-start example. For a write-heavy run, use
`--read-ratio 1 --write-ratio 3` to start **2 readers and 6 writers**.

These ratios control worker allocation; they do not guarantee the same ratio of
completed API requests. Writer counts are rounded down, with remaining workers
assigned to readers, and at least one worker of each type is always kept.
`mixed` requires `--concurrency` of at least `2`.

## Dataset determinism

The generator is seeded (`math/rand/v2` PCG per index) and uses a fixed absolute
time window — never `time.Now()` — so a given `(seed, count, namespaces)` always
produces byte-identical objects and a stable `content_hash`. Seed data and live
(store/mixed) data draw UIDs from **disjoint** ranges so writes never collide with
loaded reads. See [`datasets/seed-small.md`](datasets/seed-small.md) for the
tier-1 spec and golden fingerprint.

Templates are anonymized real PipelineRun/TaskRun manifests dropped into
[`generator/templates/`](generator/templates/) per the contract documented there;
a sample ships so the framework builds and tests run before real manifests arrive.
Each template may carry a weighted set of child TaskRun skeletons (a `taskruns/`
directory plus `childSkeletonWeights`), so generated PipelineRuns reproduce a
realistic child-record size spread rather than repeating one identical TaskRun.

## Report schema

Every run emits a JSON `Report` (`report.SchemaVersion`) — the comparison input
for later runs:

```jsonc
{
  "schema_version": "1",
  "meta": {
    "git_commit": "…", "git_dirty": false,
    "dataset_version": "seed-small-v5", "dataset_hash": "…",
    "tier": "tier1", "mode": "load",
    "started_at": "…", "duration_ms": 1234,
    "api_server_addr": "…",
    "db_type": "local", "server_image": "…"
  },
  "config": { "count": 1000, "concurrency": 8, "transport": "grpc", "seed": 42, … },
  "metrics": {
    "throughput_per_sec": 812.3,
    "total_ops": 5000, "total_errors": 0,
    "seed_load": {
      "total_instances": 1000, "failed_instances": 0, "error_rate_percent": 0
    },
    "by_op": {
      "create_record": { "count": 1000, "errors": 0, "error_codes": {},
        "p50_ms": 3.1, "p90_ms": 7.4, "p99_ms": 19.0,
        "min_ms": 1.2, "max_ms": 41.0, "mean_ms": 4.0 }
    }
  }
}
```

Percentiles are exact (nearest-rank over sorted samples); errors are classified by
gRPC status code. Map keys serialize in stable order. `metrics.seed_load` is
present only in `load` reports. Its percentage is
`100 * failed_instances / total_instances`, or zero when no instances were
attempted. Per-operation error counts and codes remain in `metrics.by_op`.
Those counters record raw API statuses, so tolerated `AlreadyExists` responses
can appear there even when `failed_instances` is zero.

### Investigating seed-load errors

Start with the instance summary and the operations with nonzero error counts.
`report_path` below is wherever you redirected the command's stdout, e.g.
`load --verify ... > load.json`:

```bash
report_path=load.json
jq '{seed_load: .metrics.seed_load,
     failed_operations: (.metrics.by_op | with_entries(select(.value.errors > 0)))}' "$report_path"
```

The report contains aggregate counts and gRPC status codes. For the underlying
server or database error, collect logs covering the run's start time. These
selectors and container names match the bundled performance deployment:

```bash
run_start=$(jq -r '.meta.started_at' "$report_path")

kubectl logs -n tekton-pipelines \
  -l app.kubernetes.io/name=tekton-results-api -c api \
  --since-time="$run_start" --timestamps --prefix --tail=-1 > api.log

kubectl logs -n tekton-pipelines \
  -l app.kubernetes.io/name=tekton-results-postgres -c postgres \
  --since-time="$run_start" --timestamps --prefix --tail=-1 > postgres.log
```

Inspect `api.log` for request failures, timeouts, and database errors. Inspect
`postgres.log` for `ERROR`, `FATAL`, deadlocks, connection-limit errors, or failed
statements around the same time. Use the report's `meta.duration_ms` to identify
the run's time window, and rerun with `--debug` (capture it with `2>`) to get the
instance UIDs/resource names needed to correlate entries. Authentication,
validation, or transport errors can occur before a database request, so they may
have no matching Postgres entry.

If a container restarted, request its previous logs with `kubectl logs --previous`
using that pod and container name. For the external database overlay, use the
database's actual namespace, pod selector, and container name; for a managed
database, inspect its provider's database logs.

### What the measurements mean

The benchmark only ever calls the deployed API, so operation metrics are **end-to-end,
client-observed** measurements of API operations (`create_result`,
`create_record`, `update_record`, `create_child`, the list queries, …). It is a
**proxy for database performance**: the API server is a thin layer over Postgres,
so with the dataset held constant (same `dataset_hash`) a change in these numbers
between two runs is the change in the underlying store.

- **`throughput_per_sec`** — total API operations completed divided by the run's
  wall-clock window (`meta.duration_ms`). The headline rate; higher is better.
- **`total_ops` / `total_errors`** — operation and failure counts across every op.
- **`by_op`** — the same breakdown per operation, because a write instantiates
  several distinct calls with very different cost. `count` is the number of samples
  the percentiles are computed from; `errors`/`error_codes` classify failures by
  gRPC status code.

**Latency percentiles** describe the *distribution* of per-call durations, not an
average — latency is skewed, and a few slow calls that a mean would hide are
exactly what a storage regression looks like. Sort all samples for an operation
fastest→slowest:

- **`p50_ms`** (median) — half of calls were this fast or faster; the typical case.
- **`p90_ms`** — 90% were this fast or faster; only the slowest 10% were worse.
- **`p99_ms`** — 99% were this fast or faster; the slow **tail**. Regressions
  (e.g. a missing index) often move p99 long before they touch p50, which is why
  the pass/fail gate below is on p99, not the mean.
- **`min_ms` / `max_ms` / `mean_ms`** — best case, worst single sample, and
  arithmetic average. `mean` is included for reference only; prefer the
  percentiles when comparing runs.

Percentiles stabilize with sample count — trust `p99` at the thousands-of-samples
scale the seed dataset produces, not at a few dozen (where `p99` is just the single
slowest call). To attribute a regression to a specific SQL statement or query plan
you still need server-side DB tooling (`pg_stat_statements`, `EXPLAIN ANALYZE`);
this benchmark is black-box and tells you *that* something regressed, not *which*
query.

## External database

To benchmark against a managed/external Postgres instead of the in-cluster one:

```bash
export BENCH_DB_URL="postgres://user:pass@host:5432/results?sslmode=require"
./test/performance/environments/kind/02-install-externaldb.sh
# The installer cannot export into this shell; set the report label here:
export BENCH_DB_TYPE=external
```

This rewires only configuration (`DB_*` config + credentials secret) — no code or
image change. Exporting `BENCH_DB_TYPE=external` (or passing
`--db-type=external`) labels reports with `db_type=external`. The benchmark
is unchanged because it only talks to the API.

## Comparing runs

Reports are self-describing (git commit, dataset hash, tier, DB backend). To
compare two runs, diff `metrics.by_op[*].p99_ms` and `throughput_per_sec` for the
same `mode` and `dataset_hash`. Guideline variance for a pass/fail gate is ±10% on
p99.

`seed-small-v5` starts a new baseline series. In addition to the corrected
deadline and tolerated-`AlreadyExists` accounting, the `records-by-label` query
now explicitly selects `PIPELINE_RUN` records. Do not compare v5 query results
with earlier dataset versions.

Before accepting a benchmark report, run compliance with that exact report:

```bash
go run ./test/compliance/suite run \
  --benchmark-report /tmp/load-report.json \
  --golden test/compliance/golden/seed-small-v5.json \
  --send-log /tmp/seed-send-log.json \
  > /tmp/compliance-report.json
```

Then require the passing evidence. The comparator verifies the exact report
SHA-256, schema, required checks, commit, dataset version/hash, and tier. It
rejects dirty Git working trees and unexpected failed operations. Fault-
injection errors are accepted only when the compliance report records the
matching expected error budget.

```bash
go run ./test/performance/benchmark compare \
  --benchmark /tmp/load-report.json \
  --compliance /tmp/compliance-report.json
```

## Tests

```bash
go test ./test/performance/...
```

Covers generator determinism and distributions, UID non-overlap, metrics
percentile math, report round-trip, and benchmark workload wiring.

## Smoke tests

The CI smoke run stands up local-db kind and gates `load`, `store`, `query`,
and `mixed` with separate compliance evidence. Load, query, and store share one
seeded database; the database is reset and seeded once more for mixed. Store
and mixed include their actual writer send logs and live-range golden
definitions.

```bash
./test/performance/environments/kind/03-smoke.sh
```

Set `SMOKE_OUTPUT_DIR` to keep the generated benchmark reports, compliance
reports, golden definitions, and send logs. The scheduled workflow sets it and
uploads that directory as a GitHub Actions artifact even when the smoke run
fails.

It also runs nightly and on demand through the `Tier-1 performance compliance`
GitHub Actions workflow.
