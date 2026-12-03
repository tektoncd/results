/*
Copyright 2026 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"github.com/tektoncd/results/test/performance/apiclient"
)

// APIClients bundles the public API transports used by the benchmark.
type APIClients = apiclient.Clients

// ClientConfig configures an authenticated benchmark API connection.
type ClientConfig = apiclient.Config

// NewAPIClients constructs the shared performance API clients.
func NewAPIClients(cfg ClientConfig) (*APIClients, error) {
	return apiclient.New(cfg)
}
