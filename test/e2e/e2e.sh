#!/bin/bash
# Copyright 2021 The Tekton Authors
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


# standard bash error handling
set -o errexit;
set -o pipefail;
set -o nounset;
# debug commands
set -x;

# cleanup on exit (useful for running locally)
cleanup() {
    # Let the disposable database finish cleanup if the main suite exits early.
    if [ -n "${restart_pid:-}" ]; then
        wait "${restart_pid}" || true
    fi
    kind delete cluster || true
}

trap cleanup EXIT

run_db_tests() {
    REPO="$1"
    local LOCAL_PG_PORT="${PG_E2E_PORT:-15432}"

    echo "Starting Postgres port-forward on localhost:${LOCAL_PG_PORT}..."
    kubectl port-forward svc/tekton-results-postgres-service "${LOCAL_PG_PORT}":5432 -n tekton-pipelines &
    PF_PID=$!

    # Wait until the forwarded port actually accepts connections instead of
    # a blind sleep. Bail after 30 seconds.
    for i in $(seq 1 30); do
        if bash -c "echo >/dev/tcp/localhost/${LOCAL_PG_PORT}" 2>/dev/null; then
            break
        fi
        if [ "$i" -eq 30 ]; then
            echo "ERROR: port-forward to Postgres did not become ready"
            kill "${PF_PID}" 2>/dev/null || true
            return 1
        fi
        sleep 1
    done

    # Build DB_URL once; suppress set -x so the password stays out of CI logs.
    set +x
    PGPASS=$(kubectl get secret tekton-results-postgres -n tekton-pipelines \
        -o jsonpath='{.data.POSTGRES_PASSWORD}' | base64 -d)
    DB_URL="host=localhost port=${LOCAL_PG_PORT} user=postgres password=${PGPASS} dbname=tekton-results sslmode=disable"

    echo "Running Postgres DB layer e2e tests..."
    local test_rc=0
    DB_URL="${DB_URL}" go test -v -count=1 -tags=e2e "${REPO}/test/e2e/db/..." || test_rc=$?
    # Migration tests create and drop their own temporary databases on the
    # same server; they never touch the deployed tables.
    if [ "${test_rc}" -eq 0 ]; then
        echo "Running database migration tests..."
        # CGO_ENABLED=1 is required because of the -race flag of go test
        CGO_ENABLED=1 DB_URL="${DB_URL}" go test -v -race -count=1 -tags=e2e "${REPO}/pkg/api/server/db/migrations/..." "${REPO}/cmd/results-admin/..." || test_rc=$?
    fi
    set -x

    kill "${PF_PID}" 2>/dev/null || true

    if [ "${test_rc}" -ne 0 ]; then
        echo "ERROR: DB layer e2e tests failed (exit ${test_rc})"
        return "${test_rc}"
    fi
}

main() {
    export KO_DOCKER_REPO="kind.local"
    export KIND_CLUSTER_NAME="tekton-results"
    export SA_TOKEN_PATH=${SA_TOKEN_PATH:-"/tmp/tekton-results/tokens"}
    export SSL_CERT_PATH=${SSL_CERT_PATH:="/tmp/tekton-results/ssl"}

    REPO="$(git rev-parse --show-toplevel)"

    ${REPO}/test/e2e/00-setup.sh
    export CGO_ENABLED=0

    if [ $# -gt 0 ] && [ "$1" == "ha" ]; then
        ${REPO}/test/e2e/01-install.sh ha
        kubectl patch configmap tekton-results-config-logging -n tekton-pipelines --type='merge' -p='{ "data": {
          "zap-logger-config": "{\n  \"level\": \"debug\",\n  \"development\": false,\n  \"outputPaths\": [\"stdout\"],\n  \"errorOutputPaths\": [\"stderr\"],\n  \"encoding\": \"json\",\n  \"encoderConfig\": {\n    \"timeKey\": \"time\",\n    \"levelKey\": \"level\",\n    \"nameKey\": \"logger\",\n    \"callerKey\": \"caller\",\n    \"messageKey\": \"msg\",\n    \"stacktraceKey\": \"stacktrace\",\n    \"lineEnding\": \"\",\n    \"levelEncoder\": \"\",\n    \"timeEncoder\": \"iso8601\",\n    \"durationEncoder\": \"string\",\n    \"callerEncoder\": \"\"\n  }\n}",
          "loglevel.watcher": "debug"}
        }'
        go test -v -count=1 --tags=e2e,e2e_ha -run TestHorizontalScaling ${REPO}/test/e2e/
    else
        ${REPO}/test/e2e/01-install.sh
        # The main PostgreSQL pod is ready and its image is cached. Run the
        # disposable database tests serially, in parallel with the API tests.
        CGO_ENABLED=1 timeout 10m go test -v -race -count=1 -parallel=1 \
            -tags=e2e,migration_restart -run '^TestRestartDuringConcurrentIndex$' \
            "${REPO}/pkg/api/server/db/migrations" &
        restart_pid=$!

        kubectl patch configmap tekton-results-config-logging -n tekton-pipelines --type='merge' -p='{ "data": {
          "zap-logger-config": "{\n  \"level\": \"debug\",\n  \"development\": false,\n  \"outputPaths\": [\"stdout\"],\n  \"errorOutputPaths\": [\"stderr\"],\n  \"encoding\": \"json\",\n  \"encoderConfig\": {\n    \"timeKey\": \"time\",\n    \"levelKey\": \"level\",\n    \"nameKey\": \"logger\",\n    \"callerKey\": \"caller\",\n    \"messageKey\": \"msg\",\n    \"stacktraceKey\": \"stacktrace\",\n    \"lineEnding\": \"\",\n    \"levelEncoder\": \"\",\n    \"timeEncoder\": \"iso8601\",\n    \"durationEncoder\": \"string\",\n    \"callerEncoder\": \"\"\n  }\n}",
          "loglevel.watcher": "debug"}
        }'
        kubectl get pod $(kubectl get pod -o=name -n tekton-pipelines | grep tekton-results-watcher | sed "s/^.\{4\}//") -n tekton-pipelines -o yaml
        go test -v -count=1 --tags=e2e $(go list --tags=e2e ${REPO}/test/e2e/... | grep -v /client | grep -v /db)
        kubectl logs $(kubectl get pod -o=name -n tekton-pipelines | grep tekton-results-watcher | sed "s/^.\{4\}//") -n tekton-pipelines

        wait "${restart_pid}"
        restart_pid=""

        # Postgres DB layer tests
        run_db_tests "${REPO}"

        # Blob log plugin tests (S3 via in-cluster MinIO)
        ${REPO}/test/e2e/02-logs-setup.sh
        go test -v -count=1 --tags=e2e,blobs -timeout 10m -run TestBlobLog $(go list --tags=e2e,blobs ${REPO}/test/e2e/... | grep -v /client | grep -v /db)

        # Clean up S3-specific resources before switching to GCS variant.
        echo "Cleaning up MinIO resources..."
        kubectl delete job minio-bucket-init -n tekton-pipelines --ignore-not-found
        kubectl delete deployment minio -n tekton-pipelines --ignore-not-found
        kubectl delete service minio -n tekton-pipelines --ignore-not-found

        # Blob log plugin tests (GCS via fake-gcs-server emulator)
        ${REPO}/test/e2e/02-logs-setup-gcs.sh
        go test -v -count=1 --tags=e2e,gcs_blob -timeout 10m -run TestGCSBlobLog $(go list --tags=e2e,gcs_blob ${REPO}/test/e2e/... | grep -v /client | grep -v /db)

        # Test GCS logging (legacy deprecated path — keep until legacy path is removed)
        kubectl apply -f ${REPO}/test/e2e/gcs-emulator.yaml
        kubectl delete pod $(kubectl get pod -o=name -n tekton-pipelines | grep tekton-results-api | sed "s/^.\{4\}//") -n tekton-pipelines
        kubectl wait deployment "tekton-results-api" --namespace="tekton-pipelines" --for="condition=available" --timeout="120s"
        kubectl delete pod $(kubectl get pod -o=name -n tekton-pipelines | grep tekton-results-watcher | sed "s/^.\{4\}//") -n tekton-pipelines
        kubectl wait deployment "tekton-results-watcher" --namespace="tekton-pipelines" --for="condition=available" --timeout="120s"
        go test -v -count=1 --tags=e2e,gcs $(go list --tags=e2e ${REPO}/test/e2e/... | grep -v /client | grep -v /db) -run TestGCSLog
    fi
}

main "$@"
