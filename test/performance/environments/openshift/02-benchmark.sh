#!/usr/bin/env bash
# Copyright 2026 The Tekton Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Phase 2 — run the store / query / mixed benchmarks at tier 2 and write reports.
#
# Reports land under BENCH_OUTPUT_DIR (default test/performance/output/tier2) tagged
# with --tier tier2. The query driver replays the committed, KubeArchive-derived
# query mix by default (see benchmark/workload).
#
# The default BENCH_COUNT matches the small/ephemeral-cluster profile (see 01-load.sh
# and postgres-patch.yaml) so a run fits the bundled 1Gi Postgres PVC and the 3Gi DB
# node. A true 5-10 GB tier-2 baseline needs a larger BENCH_COUNT (~200k) plus a
# larger Postgres volume and DB node than the committed defaults provide — that
# capture is deferred to the ephemeral-cluster follow-up (see the plan/README).
#
# Tunables (env): BENCH_OUTPUT_DIR, BENCH_COUNT, BENCH_CONCURRENCY, BENCH_DURATION.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(git rev-parse --show-toplevel)"
BENCHMARK="${ROOT}/test/performance/benchmark"
NAMESPACE="${BENCH_NAMESPACE:-tekton-pipelines}"
# shellcheck source=test/performance/environments/openshift/common.sh
source "${HERE}/common.sh"

bench::resolve_cluster "$@"
bench::start_timer
bench::phase "phase 2: benchmark (${CLUSTER})"
bench::check_target

OUTPUT_DIR="${BENCH_OUTPUT_DIR:-${ROOT}/test/performance/output/tier2}"
mkdir -p "${OUTPUT_DIR}"

COUNT="${BENCH_COUNT:-10000}"
CONCURRENCY="${BENCH_CONCURRENCY:-64}"
NAMESPACES="${BENCH_NAMESPACES:-20}"
DURATION="${BENCH_DURATION:-120}"
if [ "${CLUSTER}" = "kind" ]; then
    COUNT="${BENCH_COUNT:-2000}"
    CONCURRENCY="${BENCH_CONCURRENCY:-8}"
    NAMESPACES="${BENCH_NAMESPACES:-50}"
    DURATION="${BENCH_DURATION:-30}"
fi

SSL_CERT_PATH="${SSL_CERT_PATH:-/tmp/tekton-results/ssl}"
SA_TOKEN_PATH="${SA_TOKEN_PATH:-/tmp/tekton-results/tokens}"
CERT="${SSL_CERT_PATH}/tekton-results-cert.pem"
TOKEN="${SA_TOKEN_PATH}/all-namespaces-admin-access"
# The auth service accounts live in `default` (see test/e2e/kustomize/rbac.yaml),
# not the API namespace.
TOKEN_NAMESPACE="${BENCH_TOKEN_NAMESPACE:-default}"

common=(--cert "${CERT}" --token "${TOKEN}" --tier tier2 --count "${COUNT}" --concurrency "${CONCURRENCY}"
    --namespaces "${NAMESPACES}" --dataset seed-large --dataset-version seed-large-v1)

# Mint a token that outlives the run, then make the API reachable and pin the
# client to the deployment under test.
bench::refresh_token "${TOKEN_NAMESPACE}" all-namespaces-admin-access "${TOKEN}"
bench::api_forward "${NAMESPACE}"
BENCH_SERVER_IMAGE="$(bench::kubectl get deployment tekton-results-api --namespace="${NAMESPACE}" \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="api")].image}')"
if [ -z "${BENCH_SERVER_IMAGE}" ]; then
    echo "error: could not determine the deployed Results API image" >&2
    exit 1
fi
export BENCH_SERVER_IMAGE

bench::phase "phase 2: store"
go run "${BENCHMARK}" store "${common[@]}" --output "${OUTPUT_DIR}/store.json"

bench::phase "phase 2: query"
go run "${BENCHMARK}" query "${common[@]}" --transport both --duration "${DURATION}" --output "${OUTPUT_DIR}/query.json"

bench::phase "phase 2: mixed"
go run "${BENCHMARK}" mixed "${common[@]}" --duration "${DURATION}" --output "${OUTPUT_DIR}/mixed.json"

for mode in store query mixed; do
    report="${OUTPUT_DIR}/${mode}.json"
    go run "${BENCHMARK}" compare "${report}" "${report}" >/dev/null
done

bench::phase "phase 2: benchmark complete (${CLUSTER})"
echo "Validated reports in ${OUTPUT_DIR}"
echo "See ${HERE}/README.md for comparison and baseline promotion."
