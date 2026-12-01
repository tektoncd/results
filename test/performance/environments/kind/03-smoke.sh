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
# Functional smoke run (NOT a performance gate): run every benchmark mode at a
# small scale and bind each report to passing compliance evidence. Meant for CI
# against a tier-1 kind cluster installed by 01-install-localdb.sh.

set -euo pipefail

ROOT="$(git rev-parse --show-toplevel)"
BENCHMARK="${ROOT}/test/performance/benchmark"
COMPLIANCE="${ROOT}/test/compliance/suite"
if [[ -n "${SMOKE_OUTPUT_DIR:-}" ]]; then
    OUT="${SMOKE_OUTPUT_DIR}"
    mkdir -p "${OUT}"
else
    OUT="$(mktemp -d)"
    trap 'rm -rf "${OUT}"' EXIT
fi

SSL_CERT_PATH=${SSL_CERT_PATH:-"/tmp/tekton-results/ssl"}
SA_TOKEN_PATH=${SA_TOKEN_PATH:-"/tmp/tekton-results/tokens"}
CERT="${SSL_CERT_PATH}/tekton-results-cert.pem"
TOKEN="${SA_TOKEN_PATH}/all-namespaces-admin-access"

COUNT=${SMOKE_COUNT:-1000}
DURATION=${SMOKE_DURATION:-15}

common=(--cert "${CERT}" --token "${TOKEN}" --count "${COUNT}")

assert_json() {
    local file="$1"
    if ! python3 -c "import json,sys; json.load(open(sys.argv[1]))" "${file}"; then
        echo "FAIL: ${file} is not valid JSON" >&2
        exit 1
    fi
    echo "ok: ${file}"
}

reset_data() {
    kubectl exec -n tekton-pipelines statefulset/tekton-results-postgres -- \
        bash -c 'PGPASSWORD="$POSTGRES_PASSWORD" psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -c "TRUNCATE TABLE records, results CASCADE;"'
}

load_seed() {
    local prefix="$1"
    go run "${BENCHMARK}" load --verify "${common[@]}" \
        --send-log "${OUT}/${prefix}-seed-send-log.json" > "${OUT}/${prefix}-seed-load.json"
    assert_json "${OUT}/${prefix}-seed-load.json"
}

check_run() {
    local name="$1"
    local benchmark_report="$2"
    local send_log="$3"
    shift 3
    local args=(
        --cert "${CERT}"
        --token "${TOKEN}"
        --golden "${OUT}/golden.json"
        --send-log "${send_log}"
        --benchmark-report "${benchmark_report}"
    )
    local golden
    for golden in "$@"; do
        args+=(--golden "${golden}")
    done

    go run "${COMPLIANCE}" run "${args[@]}" > "${OUT}/${name}-compliance.json"
    assert_json "${OUT}/${name}-compliance.json"
    go run "${BENCHMARK}" compare \
        --benchmark "${benchmark_report}" \
        --compliance "${OUT}/${name}-compliance.json"
}

go run "${BENCHMARK}" dataset "${common[@]}" > "${OUT}/golden.json"
go run "${BENCHMARK}" dataset --live "${common[@]}" > "${OUT}/live-golden.json"

echo "== load --verify =="
reset_data
load_seed load
check_run load "${OUT}/load-seed-load.json" "${OUT}/load-seed-send-log.json"

echo "== query =="
go run "${BENCHMARK}" query "${common[@]}" --transport both --duration "${DURATION}" > "${OUT}/query.json"
assert_json "${OUT}/query.json"
check_run query "${OUT}/query.json" "${OUT}/load-seed-send-log.json"

echo "== store =="
go run "${BENCHMARK}" store "${common[@]}" \
    --send-log "${OUT}/store-send-log.json" > "${OUT}/store.json"
assert_json "${OUT}/store.json"
check_run store "${OUT}/store.json" "${OUT}/store-send-log.json" "${OUT}/live-golden.json"

echo "== mixed =="
reset_data
load_seed mixed
check_run mixed-load "${OUT}/mixed-seed-load.json" "${OUT}/mixed-seed-send-log.json"
go run "${BENCHMARK}" mixed "${common[@]}" --duration "${DURATION}" \
    --send-log "${OUT}/mixed-send-log.json" > "${OUT}/mixed.json"
assert_json "${OUT}/mixed.json"
check_run mixed "${OUT}/mixed.json" "${OUT}/mixed-send-log.json" "${OUT}/live-golden.json"

echo "== broken-deployment compliance self-test =="
record_name="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["instances"][0]["record_name"])' "${OUT}/golden.json")"
token="$(<"${TOKEN}")"
curl --fail --silent --show-error \
    --cacert "${CERT}" \
    --header "Authorization: Bearer ${token}" \
    --request DELETE \
    "${API_SERVER_ADDR:-https://localhost:8080}/apis/results.tekton.dev/v1alpha2/parents/${record_name}" \
    > /dev/null

if go run "${COMPLIANCE}" run \
    --cert "${CERT}" \
    --token "${TOKEN}" \
    --golden "${OUT}/golden.json" \
    --golden "${OUT}/live-golden.json" \
    --send-log "${OUT}/mixed-send-log.json" \
    --benchmark-report "${OUT}/mixed.json" > "${OUT}/broken-compliance.json"; then
    echo "FAIL: compliance passed after deleting ${record_name}" >&2
    exit 1
fi
python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); name=sys.argv[2]; assert not r["passed"]; assert any(d.get("kind") == "missing" and d.get("resource") == name for c in r["checks"] for d in c.get("differences", []))' \
    "${OUT}/broken-compliance.json" "${record_name}"
echo "ok: compliance detected deleted record ${record_name}"

echo "JSON evidence: ${OUT}"
echo "smoke run passed"
