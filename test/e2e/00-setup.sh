#!/bin/bash
# Copyright 2020 The Tekton Authors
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

set -e

export KIND_CLUSTER_NAME=${KIND_CLUSTER_NAME:-"tekton-results"}

export KIND_HOST_PORT=${KIND_HOST_PORT:-"8080"}

if ! [[ ${KIND_HOST_PORT} =~ ^[1-9][0-9]{0,4}$ ]] || (( KIND_HOST_PORT > 65535 )); then
    echo "KIND_HOST_PORT must be a decimal port from 1 to 65535" >&2
    exit 1
fi

ROOT="$(git rev-parse --show-toplevel)"

config="$(sed "s/\${KIND_HOST_PORT}/${KIND_HOST_PORT}/" "${ROOT}/test/e2e/kind-cluster.yaml")"
kind create cluster --verbosity 3 --config=- --name="${KIND_CLUSTER_NAME}" --wait=60s <<< "${config}"

