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

package report

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tektoncd/results/test/performance/metrics"
)

func sampleSnapshot() metrics.Snapshot {
	m := metrics.NewMetricSet()
	m.Start()
	for i := 1; i <= 100; i++ {
		m.Observe("create_record", time.Duration(i)*time.Millisecond, nil)
	}
	m.Observe("create_record", 5*time.Millisecond, status.Error(codes.Unavailable, "down"))
	m.Stop()
	snap := m.Snapshot()
	// Pin a deterministic duration so throughput is stable in assertions.
	snap.Duration = 2 * time.Second
	return snap
}

func TestNewReportShape(t *testing.T) {
	snap := sampleSnapshot()
	meta := Meta{GitCommit: "abc123", DatasetVersion: "seed-small-v1", Tier: "tier1", Mode: "store", DBBackend: "local"}
	cfg := Config{Count: 100, Concurrency: 8, Transport: "grpc", Seed: 42}

	r := New(meta, cfg, snap)

	if r.SchemaVersion != SchemaVersion {
		t.Errorf("SchemaVersion = %q, want %q", r.SchemaVersion, SchemaVersion)
	}
	if r.Meta.DurationMS != 2000 {
		t.Errorf("DurationMS = %d, want 2000", r.Meta.DurationMS)
	}
	op, ok := r.Metrics.ByOp["create_record"]
	if !ok {
		t.Fatal("missing create_record op report")
	}
	if op.Count != 101 {
		t.Errorf("Count = %d, want 101", op.Count)
	}
	if op.Errors != 1 || op.ExitCodes["Unavailable"] != 1 {
		t.Errorf("errors = %d, codes = %v", op.Errors, op.ExitCodes)
	}
	// 101 ops over 2s.
	if want := 101.0 / 2.0; r.Metrics.ThroughputPerSec != want {
		t.Errorf("ThroughputPerSec = %f, want %f", r.Metrics.ThroughputPerSec, want)
	}
}

func TestReportRoundTrip(t *testing.T) {
	r := New(
		Meta{GitCommit: "deadbeef", Tier: "tier1", Mode: "mixed"},
		Config{Count: 10, Concurrency: 2},
		sampleSnapshot(),
	)

	var buf bytes.Buffer
	if err := Write(&buf, r); err != nil {
		t.Fatalf("Write() = %v", err)
	}
	got, err := Read(&buf)
	if err != nil {
		t.Fatalf("Read() = %v", err)
	}
	if diff := cmp.Diff(r, got); diff != "" {
		t.Errorf("round-trip mismatch (-want +got):\n%s", diff)
	}
}

func TestReportRequiredKeys(t *testing.T) {
	r := New(Meta{Mode: "query"}, Config{}, sampleSnapshot())
	var buf bytes.Buffer
	if err := Write(&buf, r); err != nil {
		t.Fatalf("Write() = %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(buf.Bytes(), &generic); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"schema_version", "meta", "config", "metrics"} {
		if _, ok := generic[key]; !ok {
			t.Errorf("report missing top-level key %q", key)
		}
	}
	metricsObj := generic["metrics"].(map[string]any)
	for _, key := range []string{"throughput_per_sec", "total_ops", "total_errors", "by_op"} {
		if _, ok := metricsObj[key]; !ok {
			t.Errorf("metrics missing key %q", key)
		}
	}
}

func TestValidate(t *testing.T) {
	metricSet := metrics.NewMetricSet()
	metricSet.Start()
	metricSet.Observe("create_record", time.Millisecond, nil)
	metricSet.Stop()
	rep := New(
		Meta{
			GitCommit:      "abc123",
			DatasetVersion: "seed-v1",
			DatasetHash:    "hash",
			Tier:           "tier1",
			Mode:           "load",
			StartedAt:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339),
		},
		Config{Count: 1, Concurrency: 1},
		metricSet.Snapshot(),
	)
	if err := Validate(rep); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	expectedError := *rep
	expectedError.Metrics = Metrics{
		TotalOps:    1,
		TotalErrors: 1,
		ByOp: map[string]OpReport{
			"create_record": {Count: 1, Errors: 1, ExitCodes: map[string]int64{"PermissionDenied": 1}},
		},
	}
	if err := Validate(&expectedError, "PermissionDenied"); err != nil {
		t.Fatalf("Validate(expected error) = %v", err)
	}
	if err := Validate(&expectedError); err == nil {
		t.Fatal("Validate() accepted an unexpected operation error")
	}
	overBudget := expectedError
	overBudget.Metrics = Metrics{
		TotalOps:    2,
		TotalErrors: 2,
		ByOp: map[string]OpReport{
			"create_record": {Count: 2, Errors: 2, ExitCodes: map[string]int64{"PermissionDenied": 2}},
		},
	}
	if err := Validate(&overBudget, "PermissionDenied"); err == nil {
		t.Fatal("Validate() treated an expected error code as an unlimited allowance")
	}
	if err := Validate(&overBudget, "PermissionDenied", "PermissionDenied"); err != nil {
		t.Fatalf("Validate(exact error budget) = %v", err)
	}

	for name, mutate := range map[string]func(*Report){
		"schema":            func(r *Report) { r.SchemaVersion = "0" },
		"mode":              func(r *Report) { r.Meta.Mode = "compliance" },
		"identity":          func(r *Report) { r.Meta.DatasetHash = "" },
		"start time":        func(r *Report) { r.Meta.StartedAt = "invalid" },
		"config":            func(r *Report) { r.Config.Count = 0 },
		"operation metrics": func(r *Report) { r.Metrics.ByOp = nil },
		"no operations":     func(r *Report) { r.Metrics.TotalOps = 0 },
		"total errors":      func(r *Report) { r.Metrics.TotalErrors = 1 },
		"operation errors": func(r *Report) {
			r.Metrics.ByOp = map[string]OpReport{
				"create_record": {Count: 1, Errors: 1, ExitCodes: map[string]int64{"Unknown": 1}},
			}
		},
		"hidden error code": func(r *Report) {
			r.Metrics.ByOp = map[string]OpReport{
				"create_record": {Count: 1, ExitCodes: map[string]int64{"Unavailable": 1}},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := *rep
			invalid.Meta = rep.Meta
			invalid.Config = rep.Config
			invalid.Metrics = rep.Metrics
			mutate(&invalid)
			if err := Validate(&invalid); err == nil {
				t.Fatal("Validate() succeeded, want error")
			}
		})
	}
}

func TestReportSeedLoadMetrics(t *testing.T) {
	for _, tt := range []struct {
		name    string
		summary *SeedLoadMetrics
	}{
		{name: "other mode"},
		{name: "empty load", summary: &SeedLoadMetrics{}},
		{name: "successful load", summary: &SeedLoadMetrics{TotalInstances: 100}},
		{name: "one percent errors", summary: &SeedLoadMetrics{TotalInstances: 100, FailedInstances: 1, ErrorRatePercent: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mode := "load"
			if tt.summary == nil {
				mode = "query"
			}
			r := New(Meta{Mode: mode}, Config{}, sampleSnapshot())
			r.Metrics.SeedLoad = tt.summary
			var buf bytes.Buffer
			if err := Write(&buf, r); err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Metrics map[string]json.RawMessage `json:"metrics"`
			}
			if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			seedJSON, present := doc.Metrics["seed_load"]
			if tt.summary == nil {
				if present {
					t.Fatal("non-load report contains seed_load metrics")
				}
				return
			}
			var got map[string]float64
			if err := json.Unmarshal(seedJSON, &got); err != nil {
				t.Fatalf("decoding seed_load metrics: %v", err)
			}
			want := map[string]float64{
				"total_instances":    float64(tt.summary.TotalInstances),
				"failed_instances":   float64(tt.summary.FailedInstances),
				"error_rate_percent": tt.summary.ErrorRatePercent,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("seed_load JSON mismatch (-want +got):\n%s", diff)
			}
			decoded, err := Read(&buf)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(r, decoded); diff != "" {
				t.Errorf("load report round-trip mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
