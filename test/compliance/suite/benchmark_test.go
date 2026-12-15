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
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tektoncd/results/test/performance/generator"
	"github.com/tektoncd/results/test/performance/manifest"
	"github.com/tektoncd/results/test/performance/metrics"
	"github.com/tektoncd/results/test/performance/report"
)

func TestLoadBenchmarkEvidence(t *testing.T) {
	metricSet := metrics.NewMetricSet()
	metricSet.Start()
	metricSet.Observe("create", time.Millisecond, nil)
	metricSet.Stop()
	rep := report.New(
		report.Meta{
			GitCommit:      "abc123",
			DatasetVersion: "seed-v1",
			DatasetHash:    "dataset-hash",
			Tier:           "tier1",
			Mode:           "load",
			StartedAt:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
		},
		report.Config{Count: 1, Concurrency: 1},
		metricSet.Snapshot(),
	)
	path := t.TempDir() + "/benchmark.json"
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Write(file, rep); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	definitions := []*generator.DatasetDefinition{{Version: "seed-v1", ContentHash: "dataset-hash", Count: 1}}

	got, digest, err := loadBenchmarkEvidence(path, definitions, "tier1", nil)
	if err != nil {
		t.Fatalf("loadBenchmarkEvidence() = %v", err)
	}
	if got.Meta.Mode != "load" || len(digest) != 64 {
		t.Fatalf("loadBenchmarkEvidence() mode/digest = %q/%q", got.Meta.Mode, digest)
	}
	if _, _, err := loadBenchmarkEvidence(path, definitions, "tier2", nil); err == nil {
		t.Fatal("loadBenchmarkEvidence() accepted a mismatched tier")
	}

	errorMetrics := metrics.NewMetricSet()
	errorMetrics.Start()
	errorMetrics.Observe("create", time.Millisecond, status.Error(codes.PermissionDenied, "injected"))
	errorMetrics.Stop()
	errorReport := report.New(rep.Meta, rep.Config, errorMetrics.Snapshot())
	file, err = os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Write(file, errorReport); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBenchmarkEvidence(path, definitions, "tier1", []string{codes.PermissionDenied.String()}); err != nil {
		t.Fatalf("loadBenchmarkEvidence() rejected an expected error: %v", err)
	}
	if _, _, err := loadBenchmarkEvidence(path, definitions, "tier1", nil); err == nil {
		t.Fatal("loadBenchmarkEvidence() accepted an unexpected error")
	}
}

func TestValidateSendLogCoverage(t *testing.T) {
	seed := &generator.DatasetDefinition{Instances: []generator.InstanceRecord{{UID: "seed-0"}, {UID: "seed-1"}}}
	live := &generator.DatasetDefinition{Instances: []generator.InstanceRecord{{UID: "live-0"}, {UID: "live-1"}}}
	definitions := []*generator.DatasetDefinition{seed, live}

	if err := validateSendLogCoverage("load", definitions, []manifest.Entry{{UID: "seed-0"}}); err == nil {
		t.Fatal("validateSendLogCoverage() accepted a partial load log")
	}
	if err := validateSendLogCoverage("store", definitions, []manifest.Entry{{UID: "live-0"}, {UID: "live-1"}}); err != nil {
		t.Fatalf("validateSendLogCoverage() rejected a complete store log: %v", err)
	}
	if err := validateSendLogCoverage("mixed", definitions, []manifest.Entry{{UID: "live-0"}}); err != nil {
		t.Fatalf("validateSendLogCoverage() rejected a partial mixed log: %v", err)
	}
	if err := validateSendLogCoverage("mixed", definitions, []manifest.Entry{{UID: "seed-0"}}); err == nil {
		t.Fatal("validateSendLogCoverage() accepted a mixed log from the seed definition")
	}
	if err := validateSendLogCoverage("mixed", definitions[:1], []manifest.Entry{{UID: "live-0"}}); err == nil {
		t.Fatal("validateSendLogCoverage() accepted mixed mode without a live definition")
	}
}
