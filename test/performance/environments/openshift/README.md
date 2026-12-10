# Tier-2 environment (ephemeral OpenShift)

Automation for the **tier-2** performance environment: a multi-node ephemeral
OpenShift cluster targeting a 5–10 GB dataset within a ~90-minute session budget.
Tier 2 exposes planner regressions, index bloat, and lock contention that the
tier-1 kind environment (<1 GB) is too small to surface.

Every phase accepts `--cluster kind|openshift` (default `openshift`) so the whole
pipeline can be **dry-run locally on kind** before booking OpenShift time. In kind
mode the phases fall back to smaller counts and skip OpenShift-only assumptions
(multi-node, dedicated database node); kind results are dev-only, never a tier-2
baseline.

## Phases

| Script            | Phase | Does                                                                 |
| ----------------- | ----- | ------------------------------------------------------------------- |
| `00-install.sh`   | 0     | Validate the OpenShift cluster or start Kind, then install Results and tune Postgres. |
| `01-load.sh`      | 1     | Parallel seed load via the API (or `BENCH_SEED_DUMP` restore, query-only). |
| `02-benchmark.sh` | 2     | Run store/query/mixed at `--tier tier2`; validate and write JSON reports. |

`common.sh` is sourced by every phase for `--cluster` resolution and phase-budget
timing; it is not executed directly.

Both installers use the shared
[`api-client-tuning` component](../../kustomize/api-client-tuning/kustomization.yaml)
for `K8S_QPS`, `K8S_BURST`, and `AUTH_DISABLE`. Edit that file and re-install to
change API tuning; the old `BENCH_API_K8S_QPS` / `BENCH_API_K8S_BURST` overrides
are no longer used.

Phases 1 and 2 use the same `seed-large` / `seed-large-v1` dataset and namespace
pool (20 on OpenShift, 50 on Kind). Keep `BENCH_COUNT` and `BENCH_NAMESPACES`
unchanged between loading and measuring. Kind mode is a small development run;
its reports retain the `tier2` phase label and must not become OpenShift baselines.

## Safety: production cluster protection

Benchmark operations are **destructive** (database resets, Postgres tuning, high-concurrency
load) and must only run on ephemeral throwaway clusters. Each phase checks the
active Kubernetes context before making changes. Installation also waits for
the OpenShift nodes to become Ready.

**Blocked if detected:**
- ❌ Tekton Results installed in `openshift-pipelines` namespace (production deployment)
- ❌ Namespaces matching `production`, `prod-*`, or `staging` patterns
- ❌ Cluster domain doesn't match ephemeral patterns (`*.openshiftapps.com`, `*ephemeral*`, `*tmp-*`, `*test-*`)

**Override:** If a cluster has production markers but is genuinely disposable, set:
```bash
export BENCH_ALLOW_PRODUCTION=yes
./00-install.sh
```

## Usage

```bash
cd test/performance/environments/openshift

# Local dry run of the whole tier-2 pipeline on kind:
export BENCH_CLUSTER=kind
./00-install.sh && ./01-load.sh && ./02-benchmark.sh

# Real tier-2 run against a booked cluster (KUBECONFIG points at it):
export BENCH_CLUSTER=openshift
./00-install.sh && ./01-load.sh && ./02-benchmark.sh
```

## Tunables (env)

| Variable               | Purpose                                                        |
| ---------------------- | -------------------------------------------------------------- |
| `BENCH_CLUSTER`        | `kind` or `openshift` (or pass `--cluster`).                   |
| `BENCH_BUDGET_SECONDS` | Session budget for the phase-timer warnings (default 5400).    |
| `BENCH_COUNT`          | Top-level PipelineRuns to load/benchmark.                      |
| `BENCH_CONCURRENCY`    | Worker concurrency for load and benchmark.                     |
| `BENCH_NAMESPACES`     | Namespaces to spread the dataset across.                       |
| `BENCH_DURATION`       | Query/mixed run duration (seconds).                            |
| `BENCH_OUTPUT_DIR`     | Where reports are written (default `output/tier2`).            |
| `BENCH_DB_URL`         | Skips local Postgres tuning; external connection setup is manual. |
| `BENCH_SEED_DUMP`      | Restore a pg_dump snapshot as the **query-only** seed.         |

The committed defaults use a small profile with a **1 GiB Postgres PVC**, not a
provisioned 5–10 GB baseline. Increase storage and size the database node before
scaling `BENCH_COUNT`; measure the database size and record the exact settings.
Changing `BENCH_NAMESPACES` changes distribution, not the number of runs.

`BENCH_DB_URL` currently only skips database tuning in the OpenShift installer;
it does not configure the external connection or remove local Postgres. The
automated external-DB installer is available under `../kind/02-install-externaldb.sh`.

## Establishing and using baselines

`baselines/current` is pending a validated 5–10 GB run on a booked multi-node
OpenShift cluster. Start with a clean checkout that matches the API build and a
fresh database. After Phase 1 and before Phase 2, measure the seeded database
size. For bundled PostgreSQL, run the following on the benchmark context.

```bash
kubectl exec -n tekton-pipelines statefulset/tekton-results-postgres -- \
  bash -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" \
    -Atc "SELECT pg_database_size(current_database())"'
```

Keep the measured bytes, node and volume sizes, database tuning, and benchmark
settings with the capture. Phase 2 records the deployed API image in each
report and validates that each mode has successful samples and zero operation
errors. Verify the API build commit and workload metadata before promotion.

### Save your first baseline

```bash
cd test/performance

# Get the current commit SHA
COMMIT=$(git rev-parse --short HEAD)

# Create baseline directory
mkdir -p baselines/current

# Save the query report (primary performance gate)
cp output/tier2/query.json \
   baselines/current/tier2-seed-large-v1-${COMMIT}.json

# Optionally save store and mixed for full coverage
cp output/tier2/store.json \
   baselines/current/tier2-seed-large-v1-${COMMIT}-store.json
cp output/tier2/mixed.json \
   baselines/current/tier2-seed-large-v1-${COMMIT}-mixed.json

echo "Baseline saved: tier2-seed-large-v1-${COMMIT}.json"
```

The naming convention is `<tier>-<dataset-version>-<commit>.json`:
- `tier2` — this is a tier-2 ephemeral OpenShift run
- `seed-large-v1` — the dataset version (bump when generator/schema/postgresql.conf changes)
- `${COMMIT}` — short SHA of the Results commit the API server was built from

### Compare future runs against the baseline

After a change, provision a fresh database, load the same seed dataset, and run
the same benchmark profile. Prior writes from the same mode cause duplicate
create errors. Compare the new report against the matching baseline.

```bash
go run ./test/performance/benchmark compare \
  test/performance/baselines/current/tier2-seed-large-v1-"${BASELINE_COMMIT}".json \
  test/performance/output/tier2/query.json
```

`BASELINE_COMMIT` is the short SHA from the baseline filename. The gate exits
nonzero on missing or failed samples, mismatched workloads, or p99 and
throughput regressions beyond the default 10% threshold. Tune that threshold
after repeat OpenShift captures establish run-to-run variance.

### Milestone gates

Keep the validated before and after reports in
`baselines/<milestone>/<tier>-<dataset-version>-<commit>-<mode>.json`, for
example `baselines/indexing-07/tier2-seed-large-v1-abc1234-query.json`.

| Milestone group | Phases | Expected result |
| --- | --- | --- |
| Indexing | 07–10 | Lower query p99 and no store regression |
| Label selector | 11–13 | Lower label-list p99 and no store regression |
| Kubernetes-style API | 14–16 | New API within its p99 target and stable existing modes |
| Generic storage | — | No regression against the PostgreSQL baseline |
